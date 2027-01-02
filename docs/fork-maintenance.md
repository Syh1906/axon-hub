# Fork 维护台账

## Responses 缓存诊断、上游账号亲和与历史比较（v1.0.0-rc1-fork.71）

从 fork.70 升级不需要数据库迁移或新增必填配置。账号亲和默认关闭，不改变会话头。同步时核对[模板校验](../internal/server/biz/channel_merge_test.go)和[请求头覆盖](../internal/server/orchestrator/override.go)：模型条件未命中时不写空头，也不覆盖前序渠道规则。回退前移除使用 `{{.UpstreamAffinity}}` 的规则，见[发布说明](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.71)。

- [渠道请求头覆盖](zh/guides/request-override.md#让上游在重连后识别同一会话)可选发送独立账号提示。同步时核对[原生流隔离、匿名禁用与 HTTP 回退](../internal/server/orchestrator/affinity_wire_test.go)，以及 [HTTP 客户端缺键续聊](../internal/server/api/responses_protocol_continuation_test.go)。
- [执行诊断](zh/guides/codex-integration.md#websocket-与-http-回退)沿用派发快照的可选 JSON 字段，无数据库迁移。同步时用[恢复测试](../internal/server/api/responses_replay_test.go)与[回退测试](../internal/server/orchestrator/responses_transfer_persistence_test.go)核对最终协议和上传确认，用[摘要测试](../llm/transformer/openai/responses/cache_diagnostics_test.go)核对调用方隔离和物理握手。
- [混合历史](../llm/transformer/openai/responses/websocket_retention.go)大项摘要保留字符串、数字词法和键序，只忽略结构空白。原有模式开关不变。[差异测试](../llm/transformer/openai/responses/websocket_mismatch_test.go)覆盖大字符串、重复键与只观察不发送增量的 shadow 模式。

## 流式交付与渠道健康判定（v1.0.0-rc1-fork.70）

流式工具调用可能先读到完成帧，随后才确认已写给客户端。旧版在交付结果确定前关闭中间件，导致 HTTP 渠道被标为不稳，WebSocket 渠道还可能累计连接故障并误熔断。

- [流式收尾](../internal/server/orchestrator/inbound.go)先完成上游尾帧和用量处理，再根据结束帧或已验证的聚合结果及交付确认判定请求状态。中间件只关闭一次，保留首次关闭错误。
- [健康门控](../internal/server/orchestrator/health_gate_middleware.go)和会话归属使用同一交付结果。[取消判定](../internal/server/orchestrator/health_gate_outcome.go)区分管理员中断、客户端写入失败和正常清理，避免把真实断流当成取消。
- [上游聚合](../internal/server/orchestrator/outbound.go)保留尾帧错误。转换器补出的结束标记不能单独证明生成成功。[Ollama 聚合器](../llm/transformer/ollama/outbound.go)以 `done: true` 为完成依据，[聚合测试](../llm/transformer/ollama/outbound_test.go)覆盖文本和多帧工具调用。
- [性能统计中间件](../internal/server/orchestrator/performance.go)在用量确定后提交一次样本。无需数据库迁移或渠道配置变更。
- 同步上游时核对[工具调用与恢复探测](../internal/server/orchestrator/health_gate_orchestrator_test.go)、[取消与断流](../internal/server/orchestrator/health_gate_outcome_test.go)、[交付顺序和关闭错误](../internal/server/orchestrator/inbound_test.go)以及[聚合计数](../internal/server/orchestrator/performance_test.go)。保留真实故障的熔断阈值和单次探测并发限制。

## 请求列表的 PostgreSQL 查询开销（v1.0.0-rc1-fork.69）

在大表上，PostgreSQL 可能为只返回几十行的续聊筛选编译整套关联条件。[请求查询](../internal/ent/request_log_read.go)在自有只读事务内执行 `SET LOCAL jit = off`，沿用原有主库或读副本路由。列表、翻页边界、总数和状态统计在启用折叠时使用该路径，递归计数和历史查询也受保护。整页没有可能接续的请求时，[计数缓存](../internal/server/gql/request_continuation.go)直接记录零，避免逐行补查。

同步时核对[事务和连接复用测试](../internal/server/gql/request_log_postgres_test.go)、[读库路由测试](../internal/server/db/consumption_primary_test.go)和[续聊回归测试](../internal/server/gql/request_continuation_test.go)。变更续聊判定时同步核对前置条件。用 PostgreSQL 对比相同时间范围和页大小下的执行计划、编译耗时与结果，覆盖有接续和无接续两种页面。

## 渠道余额按行更新（v1.0.0-rc1-fork.68）

[渠道列表](zh/guides/channel-management.md#查询上游余额与跟随倍率)按渠道刷新已启用且已关联账号的 Key。同步上游时核对列表摘要与完整详情的缓存隔离、手动刷新绕过到期判断、同账号查询复用和跨账号隔离。检查慢 Key 后的剩余任务仍逐把复核配置，Sub2API 先返回的金额或倍率可独立保存，管理地址变更后旧请求不能回填。

管理接口增加 `refreshAssignedChannelUpstreams`，保留原逐 Key 接口。按渠道刷新也在 GraphQL 请求级事务之外执行。前后端需配套更新，无数据库迁移。

Sub2API 识别和刷新共用 [余额查询](../internal/server/biz/upstream/balance_query.go)，在 `/v1/usage` 请求中指定 `view=balance`，兼容旧站点的完整响应。核对钱包、订阅与 Key 额度，缺少累计消费时不填零。今日用量按 UTC 小时一次分配修订记录，复用全局元数据。用[小时缓存测试](../internal/server/biz/channel_usage_performance_test.go)核对半小时时区、夏令时、空小时、历史更正及回滚。

## 本地续聊失败后的完整输入接续（v1.0.0-rc1-fork.68）

[请求列表](zh/guides/codex-integration.md#本地续聊失败后补发完整输入)将确认未派发的本地历史缺失折叠到紧邻的成功补发。历史数据按查询时的证据判断，无需迁移。原始状态、用量、计费和渠道成功率口径保持不变。

同步上游时用[接续回归测试](../internal/server/gql/request_continuation_test.go)核对列表、分页、状态计数和展开历史的一致性。保留客户端取消的独立判定，核对预热握手缺少轮次、补发缺少轮次、单侧缺少线程头、10 秒窗口的起止边界、并发请求、上游同名错误及网关自行补全历史。

## 未发布：渠道×模型缓存命中率与缓存有效时长只读查询（2026-12-31）

未发布改动，新增 `usage_logs.prompt_cached_tokens_reported` 与 `budget_charges.usage_cached_tokens_reported` 可空布尔列（Ent 自动迁移，无需数据迁移）。原有路由、会话粘性与现有统计接口保持不变。

### 同步上游时核对

- 缓存读量显式上报标记：[统一用量模型](../llm/model.go)新增 `Usage.CachedTokensReported`（`json:"-"`），通过各协议共享检测函数覆盖 [OpenAI Chat/Images 与兼容适配器](../llm/transformer/openai/usage.go)（含 [aggregator](../llm/transformer/openai/aggregator.go)、OpenRouter、NanoGPT、Cline、Copilot）、[OpenAI Responses](../llm/transformer/openai/responses/usage.go)（含 [aggregator](../llm/transformer/openai/responses/aggregator.go)、Compact、流式转换与 [Sub2API 计量器](../internal/server/orchestrator/responses_meter.go)）、[Anthropic](../llm/transformer/anthropic/usage.go)（含流式转换与 [aggregator](../llm/transformer/anthropic/aggregator.go)）及 [Gemini](../llm/transformer/gemini/usage_json.go)（含图像、流式转换与 [aggregator](../llm/transformer/gemini/aggregator.go)）。经[用量日志服务](../internal/server/biz/usage_log.go)写入 [`usage_logs.prompt_cached_tokens_reported`](../internal/ent/schema/usage_log.go)（可空布尔，跳过 GraphQL 暴露，纳入[在线备份](../internal/server/backup/types.go)与[恢复](../internal/server/backup/restore_usage.go)），并在 [`budget_charges.usage_cached_tokens_reported`](../internal/ent/schema/budget_charge.go) 与[预算恢复](../internal/server/biz/budget_recovery.go)中保持显式零证据不丢失、迟到刷新不降级覆盖。核对各协议 `CachedTokensReported`、计量器与恢复单元测试。
- 渠道×模型缓存命中率与续轮有效时长聚合：`/admin/graphql` 新增只读查询 `channelModelCacheRetentionStats`（[GraphQL Schema](../internal/server/gql/channel_model_cache_retention.graphql)、[gqlgen 配置](../internal/server/gql/gqlgen.yml)中的 `Int64` 标量映射、[聚合服务](../internal/server/biz/channel_cache_retention.go)、[查询与覆盖层](../internal/server/biz/channel_cache_retention_query.go)、[续轮配对与估算](../internal/server/biz/channel_cache_retention_pairing.go)及[Resolver](../internal/server/gql/channel_model_cache_retention.resolvers.go)）。服务账号需同时持有 `read_requests` 与 `read_channels` 且严格限定在所属 `project_id`（含聚合事实、硬删渠道快照回填、跨窗口前驱回溯与按项目隔离的缓存键），拒绝 `personal` 密钥与越权 `projectID`。全量命中率直接按 `usage_logs` 的 `(channel_id, model_id)` 分批汇总并排除非法 Token 计数；续轮配对统一以执行开始时间轴排序、按 `usage_logs.created_at` 锚定入窗归属，先在完整同模型跨渠道会话序列上确定相邻前驱（含下游取消但上游完成轮次、跨起点落库请求与按完成时刻界定的跨窗口回溯），区分序列占位与唯一可比赢家执行，再按 `selection.key_ref`/`upstream_ref`/`ws_endpoint` 三态身份与缓存读量上报证据划分为互斥五桶并计算参考推测时长，同时输出 `rawDataAvailableFrom` 与 `partialRawCoverage`。核对[聚合与边界测试](../internal/server/biz/channel_cache_retention_test.go)及[GraphQL HTTP 鉴权与大整数测试](../internal/server/gql/channel_model_cache_retention_test.go)。

## 未发布：Responses WebSocket 大历史混合前缀续聊、连接复用与传输观测（2026-12-30）

未发布改动，无需数据库迁移。大历史混合前缀续聊与对应的 HTTP → WS 图片优化后置均默认关闭，原有重试、重放边界与原生 WS 退避策略不变。

### 同步上游时核对

- 反代源端口头拦截与连接池归因：[头过滤表](../llm/httpclient/utils.go)在 `blockedHeaders` 新增 `X-Real-Port`、`X-Remote-Port`、`X-Client-Port`，仅作用于自动合并入站头，原始入站头、插件钩子与显式渠道头覆盖保持不变。[WS 执行器](../llm/transformer/openai/responses/websocket_executor.go)与[传输计时](../llm/httpclient/transport_progress.go)记录连接池未命中原因与头差异分类（`port_only`、`window_id`、`other`），追踪表仅存固定长度 SHA-256 摘要与非敏感关闭原因，不存储或输出头值、正文或地址。核对[头过滤测试](../llm/httpclient/utils_test.go)与[连接池头矩阵测试](../llm/transformer/openai/responses/websocket_large_history_test.go)（`TestWebSocketPoolHeaderMatrixAndPortBlocking`）。
- 大历史混合前缀配置与保留：[配置](../conf/conf.go)、[示例配置](../config.example.yml)与[请求载荷服务](../internal/server/biz/request_payload.go)在 `request_payload` 下新增默认关闭的 `responses_ws_large_history_mode`（`off`/`shadow`/`trial`，默认 `off`）和 `responses_ws_large_history_trial_percent`（`0–100`，默认 `0`，`trial` 须为 `1–100`、非 `trial` 须为 `0`），经[渠道 WS 策略](../internal/server/orchestrator/channel_websocket.go)仅基于客户端会话头或 trace 线程/追踪 ID 做稳定分桶，并绑定至主连接首次建链以隔离已有会话。[历史保留](../llm/transformer/openai/responses/websocket_retention.go)在总输入超过 16 MiB 默认上限时启用逐项混合证据（`<= 64 KiB` 项克隆原文保留 `jsonRawEqual` 键序与 `"status"` 容差且拒绝重复键歧义输入，`> 64 KiB` 大项仅存长度与 SHA-256），按上限提前止损，以独立 16 MiB 预算隔离 `shadow` 对照，支持多轮增量追加、无歧义终态校验与强制恢复当轮发全量后再续聊。核对[大历史与 16 MiB/25 MB 测试](../llm/transformer/openai/responses/websocket_large_history_test.go)（含 `TestWebSocketReal16MiBBoundaryAnd25MBDecodableImages`）、[强制恢复后续聊集成测试](../internal/server/api/responses_replay_test.go)（`TestResponsesHTTPMatchedPrefixRecoveryContinuesDeltaNextTurn`）与[原生流隔离测试](../internal/server/api/responses_adaptive_test.go)。
- HTTP → WS 图片优化解耦：仅当 HTTP → WS Responses 请求处于 `enforce` 模式时，由[传输挂载](../internal/server/orchestrator/request_transport.go)与[渠道 WS 策略](../internal/server/orchestrator/channel_websocket.go)共用 `shouldDeferWSImageOptimization` 将图片优化后置到[写帧前](../llm/transformer/openai/responses/websocket_lease_write.go)经 `OptimizeEphemeralRequestImages`（[图片优化服务](../internal/server/biz/request_image_optimization.go)，不把编码器池化缓冲写入请求级 `bodyInspection` 缓存）作用于实际出站帧，走 HTTP 分发（含直走 HTTP 与 WS 回退）时经[传输执行器](../llm/transformer/openai/responses/transport_executor.go)执行 `OptimizeHTTPBody`。`off`/`shadow` 与非 Responses 入站保持原有优化时机。核对[真实 PNG 优化器解耦与预算/缓存失效端到端测试](../internal/server/orchestrator/responses_optimization_test.go)（`TestEndToEndRealPNGOptimizerDecoupledFromWSPrefixAcrossCacheExpiryAndBudgetExhaustion`）。
- 准备阶段热点裁剪：[直通快路径](../internal/server/orchestrator/pass_through.go)跳过 HTTP → WS 的冗余整包转换编码，重编码时仍保障模型映射生效。[协议适配](../llm/transformer/openai/responses/protocol_codec.go)通过 `jsontext` 原地扫描顶层键，单义 HTTP 目标无 WS 专有字段时零拷贝返回，遇到重复顶层键或非规范大小写 envelope 键时回退原有结构体与 map 规范化校验。[缓存采样](../internal/pkg/usageanalytics/cache.go)对 Responses 载荷按 `jsontext` 字节偏移零拷贝切片并单遍流式扫描数字溢出与 `cache_control`（支持转义键名），与通用路径语义一致。核对[直通测试](../internal/server/orchestrator/responses_optimization_test.go)、[协议适配测试与 21 MB 基准](../llm/transformer/openai/responses/websocket_large_history_test.go)及[缓存采样等价测试与 21 MB 基准](../internal/pkg/usageanalytics/cache_test.go)。
- 计时缺口修补、逐请求分段耗时与原生 WS 拒收关联：[流进度](../internal/contexts/stream_progress.go)与[事件计时](../internal/contexts/responses_event_timing.go)补齐 `tool_search_call`、`mcp_call`、`local_shell_call`、`shell_call`、`apply_patch_call`、视频调用、无参已完成调用及仅终态/仅 `output_item.done` 识别，排除失败/取消终态与未完成占位项，保持 `first_event_ms` 与 `content_write_ms` 独立语义。[执行传输日志](../internal/server/orchestrator/request_transport.go)仅在确认正文已写出时计算 `read_to_written_ms`，按 `time.Duration` 累加并输出各子段（含直通适配、落库与失败排队等待），并发竞速车道克隆独立计时实例。[恢复准备](../internal/server/orchestrator/responses_attempt.go)与[续聊提交日志](../internal/server/orchestrator/responses_capture.go)记录拒收原连接的 `refused_idle_ms`、`refused_age_ms`、`refused_connection`、`refused_connection_id`、`refused_generation`，补齐晚恢复 `restored_bytes` 并在中断路径区分 `interrupted` 与 `next_delta_succeeded`。核对[事件计时测试](../internal/contexts/responses_event_timing_test.go)与[分段耗时/拒收捕获测试](../internal/server/orchestrator/responses_optimization_test.go)。

## rc1-fork.66 分组报销账务口径、密钥管理与 Responses WS 超时探活（2026-12-29）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.66)从提交 [`2a6a6234`](https://github.com/Syh1906/axon-hub/commit/2a6a6234c8f3573abc0608fa6c0f8762f16e4405) 发布。[前置分支测试](https://github.com/Syh1906/axon-hub/actions/runs/52511200526)暴露出 `521d37c4` 遗留的两项回归（`seedance_video_test` 手工路由未挂载 `WithInferenceDeadline` 导致 2 秒写超时断连，以及 WebSocket 尾帧发送进入 `writer.Close` 与 `uploadedAt` 之间快响应对端丢进度控制帧）。在 `2a6a6234` 补齐测试中间件并暂存尾帧发送期间的对端推理进度、按序在 `TransportUploaded` 后回放后，发布提交的[测试](https://github.com/Syh1906/axon-hub/actions/runs/52515616735)、[构建](https://github.com/Syh1906/axon-hub/actions/runs/52515616783)、[静态检查](https://github.com/Syh1906/axon-hub/actions/runs/52515616643)和 [Go 漏洞检查](https://github.com/Syh1906/axon-hub/actions/runs/52515616796)均一次通过。

[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/52517187226)构建 Linux amd64、arm64 镜像，在 PostgreSQL 17 上验证启动。唯一附件 `release.json` 的 SHA-256（`58bc0580345d51a2516b8e854cd9bb265fcabbacbdc436eed90100c617d7d2f6`）与 GitHub 记录一致。两站使用清单中的固定摘要 `sha256:7efc856744e8f35aff4d3a3a6266e5358da49a5472a0f1957ce49b5d72dc150e`。配套插件 [`syh1906.group-reimbursement` 0.3.0](https://github.com/Syh1906/axon-hub-plugins/releases/tag/group-reimbursement-v0.3.0) 已同步在插件市场发版上架。

### 同步上游时核对

- 分组报销与严谨未计价口径：`requests` 新增可空三态字段 `billing_dispatched`（`true` 已派发、`false` 确证未派发、`NULL` 历史/未知保守留待核验），经 `BudgetService.UpdateDispatch`、`budgetExecutor`、`RequestService.MarkRequestUndispatched` 与 `RecoverAttempt`（仅唯一 `StatusPrepared` 执行）写入，并纳入 `consumptionStatisticFields["Request"]` 与在线备份/恢复；统计与归档（`billing_version = 2`，免计费归档 `pricing_complete = NULL`，渠道快照升至版本 7 并退场 `fork.31` 快升路径）排除 `billing_dispatched = FALSE` 与无账单 `openai/alpha_search` 的未计价误报；分组月度摘要与月榜透传 `priced`（`pricedRequestCount`）。核对[派发测试](../internal/server/orchestrator/budget_test.go)、[统计三态与失效测试](../internal/server/biz/consumption_pricing_test.go)、[备份恢复测试](../internal/server/backup/restore_test.go)及[插件报表测试](../internal/server/plugin/group_report_test.go)。
- 密钥归属权限与批量管理：`DeleteAPIKeys`、`ApplyKeyManagement`、`PreviewKeyManagement` 及单钥预算写操作均按主库权威用户校验创建者本人或系统 Owner（同步 OIDC `syncUserInfo` 后失效 `UserCache`），`noauth` 密钥全线禁写；`internal/server/gql/transaction.go` 按请求级字段跳过 `applyKeyManagement` 外层事务并拒绝混用，行内 `FOR UPDATE` 提交后去重失效已提交密钥缓存。修复 `allowedIps` 空值、拆分 `modelMappings` 读写与导入校验，保留 `Role.scopes` 更新存在性语义，收敛前端 GraphQL 安全错误分类。核对[删除测试](../internal/server/biz/api_key_delete_test.go)、[双向旧缓存测试](../internal/server/biz/api_key_management_test.go)、[事务分类测试](../internal/server/gql/graphql_skip_tx_test.go)与[HTTP 行隔离测试](../internal/server/gql/apply_key_management_http_test.go)。
- Responses WS 超时、探活与推理期限：核对[嵌套计时测试](../llm/pipeline/websocket_phase_timeout_test.go)、[双站测试](../internal/server/api/responses_two_gateways_timeout_test.go)、[探活](../llm/transformer/openai/responses/websocket_heartbeat_network_test.go)、[尾帧发送期进度保序](../llm/transformer/openai/responses/websocket_heartbeat_state_test.go)（`TestWebSocketProgressDuringUploadFinalize`）、[礼貌关闭](../llm/transformer/openai/responses/websocket_graceful_network_test.go)、[各健康策略](../internal/server/orchestrator/responses_health_websocket_test.go)与[推理入口](../internal/server/middleware/inference_deadline_test.go)。渠道探活默认关闭，握手预算可按渠道切回旧值。
- [跨协议模型目录](zh/api-reference/openai-api.md#跨协议模型目录)（[Issue #11](https://github.com/Syh1906/axon-hub/issues/11)）：用[目录测试](../internal/server/api/billing_receipt_and_catalog_test.go)核对默认返回仅支持 Messages 或 Gemini 模型的输入类型与推理能力，混合路由仅返回各渠道映射后均支持的推理档位。

### 云悠与泉哥部署验收

云悠、泉哥依次从 fork.65 单实例重建（本次 Ent 自动为 `requests` 表新增可空布尔列 `billing_dispatched`，无 data migration）。两站各等待约 30 秒后仍有在途请求。下表使用北京时间，在途样本取自切换前 30 分钟内创建且采样时仍在等待或处理的请求，恢复后新请求统计至 20:22:15。

| 站点 | 本机恢复健康 | 重建至健康 | 切换前在途样本 | 重建至健康期间新建 | 恢复后新请求（均写入 `billing_dispatched=true`） |
| --- | --- | ---: | --- | --- | --- |
| 云悠 | 20:20:14 | 7.461 秒 | 1 条完成、27 条取消、1 条失败 | 1 条取消、1 条处理中 | 94 条完成、27 条处理中、1 条失败 |
| 泉哥 | 20:22:03 | 6.689 秒 | 6 条取消 | 1 条完成、1 条处理中 | 6 条完成、3 条处理中 |

两站升级后均实测确认 `requests.billing_dispatched` 列已自动添加（`boolean`、可空），恢复后的全部自然业务请求均已正常写入派发标记。本机与公网健康接口均返回发布提交，35 项首页资源、初始化、匿名鉴权（401）和跨域预检（204）均通过；应用重启次数均为 0，PostgreSQL 容器未重建，核心资产计数（云悠 52 渠道 / 54 模型 / 2 项目 / 8 密钥；泉哥 33 渠道 / 35 模型 / 1 项目 / 31 密钥）保持一致，未创建数据库备份，未主动发起计费请求。

两站均已清理临时配置副本并写入收据，保留 fork.65 供回退，解锁后 `axonhub-disk@images.service` 自动回收 fork.64（云悠释放 260,800,512 字节、泉哥释放 268,206,080 字节）。保留的 fork.65 镜像只能回退应用进程，不会撤销 `requests.billing_dispatched` 新增列及已写入的账务与归档数据，本流程未建立数据库恢复点（应用回退亦会失去本版账务派发标记、密钥管理与 WS 探活修复）。

泉哥已于 20:26:24 在站点所有者正式登录后的后台「插件 → 插件市场」将 `syh1906.group-reimbursement` 从 `0.2.0` 升级至 `0.3.0`（数据库 `plugins` 表确认 `version = 0.3.0`、`enabled = true`，4/4 权限完整且运行正常）。实测「消耗排行榜 → 本月 → 密钥分组」时，`RankedConsumption` 接口返回 27 个分组的 `0.3.0` `groupReport`（含「可报销额度」「超额费用」两列），逐项对照确认 13 个已配置额度且存在未计价请求（`unpricedRequestCount > 0`、`pricedRequestCount > 0`）的混合计价分组均返回非空额度与超额金额；页面已渲染含上述两列的 9 列表头及 27 行虚拟占位高度，受 Tern 画中画 `390×281` 视口压缩（表格滚动容器 `clientHeight = 0`）限制，本次未在页面 DOM 中直接读出虚拟行单元格文案与「待核验」角标。

## rc1-fork.65 Responses WS 故障隔离与推理上传（2026-12-29）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.65)从提交 [`6ab7fea1`](https://github.com/Syh1906/axon-hub/commit/6ab7fea1974fad61a65b2b6c8a487396e15815b7) 发布。[首次静态检查](https://github.com/Syh1906/axon-hub/actions/runs/52438065600)报告的 15 项问题修正后，发布提交的[测试](https://github.com/Syh1906/axon-hub/actions/runs/52440543324)、[构建](https://github.com/Syh1906/axon-hub/actions/runs/52440543339)、[静态检查](https://github.com/Syh1906/axon-hub/actions/runs/52440543373)和 [Go 漏洞检查](https://github.com/Syh1906/axon-hub/actions/runs/52440544059)均通过。

[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/52441757874)构建 Linux amd64、arm64 镜像，在 PostgreSQL 17 上验证启动。唯一附件 `release.json` 的 SHA-256 与 GitHub 记录一致。两站使用清单中的固定摘要 `sha256:2f2318ab6f9d5ebd605588616fd0b3c54d2de960953001d488d9e75ac7a7910b`。

### 同步上游时核对

- [连接池](../llm/transformer/openai/responses/websocket_pool_fault_test.go)：同步上游时，在 Linux 下用 `-race` 验证停读的 TLS 连接不阻塞其他会话、读错后旧租约不能再写、回收只归还一次历史预算。写后结果未知时不得改走 HTTP 或备用渠道。
- [能力与新建保护](../internal/server/biz/channel_websocket_dial.go)：协议拒绝与临时拨号失败分开。核对[三方言回查](../internal/server/biz/channel_websocket_sql_test.go)不会越过过期的拒绝记录恢复更早的验证。
- [续聊与计费](../internal/server/orchestrator/execution_safety_test.go)：写前超限保留父响应，缩小输入后仍可复用。含有可能执行证据时不得撤销派发。排查跨站请求见 [Codex 接入](zh/guides/codex-integration.md#客户端-ws-与渠道-ws)。
- [推理上传](../internal/server/api/request_body_error_test.go)：核对追踪开关、压缩和配额拒绝不改变各协议的错误格式。字典缺失仍用 409 和缺失确认头，客户端取消不写 499。

### 泉哥与云悠部署验收

泉哥、云悠依次从 fork.64 单实例重建。两站各等待约 30 秒后仍有在途请求。下表使用北京时间，在途样本取自切换前 30 分钟内创建且采样时仍在等待或处理的请求。恢复后新请求统计至 11:46:53。

| 站点 | 本机恢复健康 | 重建至健康 | 切换前在途样本 | 重建至健康期间新建 | 恢复后新请求 |
| --- | --- | ---: | --- | --- | --- |
| 泉哥 | 11:42:31 | 36.904 秒 | 9 条取消 | 4 条完成、3 条取消 | 144 条完成、9 条处理中、2 条取消 |
| 云悠 | 11:44:52 | 7.635 秒 | 2 条完成、37 条取消、1 条失败 | 9 条完成、1 条失败 | 154 条完成、37 条处理中 |

云悠两条失败请求的关联执行分别记录为客户端取消和网关错误。不能仅凭切换窗口认定所有取消和失败都由重建引起。重建至健康的耗时不等于实际停机时长。

两站本机和公网均返回发布提交，34 项首页资源、初始化、匿名鉴权和跨域预检均通过。应用重启次数均为 0，运行配置与升级前一致，PostgreSQL 容器未重建。无需数据库迁移，未创建数据库备份。验收只统计自然业务流量，未主动发起计费请求。即时验收不代表长期稳定性结论。

两站 Nginx 为 400、408、499 和 5xx 启用独立异常日志，不记录请求正文、路径、查询参数、客户端 IP 或认证头。各站以回环中断上传验证 400 写入，正常 200 不写入。日志每日轮转，每小时检查 100 MB 阈值，压缩保留 14 份。代理和应用超时未调整。

两站均清理了临时配置副本，保留 fork.64 供回退，自动回收 fork.63。回退应用到 fork.64 会失去本版连接故障隔离、写前超限保留父响应和上传错误分类修复，不会撤销独立的 Nginx 日志配置。

## rc1-fork.64 Responses WS 连续拒收与发版交接（2026-12-28）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.64)从提交 [`ecec722e`](https://github.com/Syh1906/axon-hub/commit/ecec722e94769728caa7604323ad3aa2f65a68a6) 发布。同一提交的[测试](https://github.com/Syh1906/axon-hub/actions/runs/52308464321)、[构建](https://github.com/Syh1906/axon-hub/actions/runs/52308464289)、[静态检查](https://github.com/Syh1906/axon-hub/actions/runs/52308464403)和 [Go 漏洞检查](https://github.com/Syh1906/axon-hub/actions/runs/52308464301)均通过。

[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/52310326635)构建并验证 Linux amd64、arm64 镜像。唯一附件 `release.json` 的 SHA-256 与两站部署收据一致。两站使用清单中的固定摘要 `sha256:d378970b73d0178f1c981ac950ae6db063ca2ea1f4f8414c8160113329421eb8`。

### 同步上游时核对

- [续聊](zh/guides/codex-integration.md#websocket-与-http-回退)：保留按已交付响应隔离的 4／8／16 轮全量间隔。同步上游时用[多流用例](../internal/server/api/responses_adaptive_test.go)核对实际发帧、工具历史、独立流与单次结算。HTTP 入口不参与退避。
- [发版交接](zh/development/release.md#同机双实例交接)：保留升级前登记、已接纳轮次排空和超时强制取消的先后关系。核对[交接配置](../docker-compose.handoff.yml)的独立端口、缓存目录、共享任务归属和迁移禁用条件。新旧实例不能迁移已建立的物理连接。

### 云悠与泉哥部署验收

云悠、泉哥依次从 fork.63 升级。下表使用北京时间，按各站部署收据分别统计至验收时，恢复后新请求的观察时长不同。

| 站点 | 本机恢复健康 | 重建至健康 | 切换前在途样本 | 重建至健康期间新建 | 恢复后新请求 | 验收时间 |
| --- | --- | ---: | --- | --- | --- | --- |
| 云悠 | 22:24:04 | 2.132 秒 | 0 条 | 0 条 | 0 条 | 22:24:10 |
| 泉哥 | 22:52:49 | 8.022 秒 | 1 条取消 | 0 条 | 15 条完成、2 条处理中 | 22:54:34 |

两站本机和公网健康检查、34 项首页资源、初始化、匿名鉴权和跨域预检均通过。泉哥直接重建应用，升级前后运行配置指纹不同，验收时运行配置与 Compose 声明一致。两站 Compose 文件均未改动，应用重启次数均为 0，PostgreSQL 容器未重建。

本次升级无需数据库迁移，未创建数据库备份。验收后两站均清理了临时配置副本，当时保留 fork.63 供回退。回退到 fork.63 会失去连续拒收后的自适应退避和同机双实例交接能力。

## rc1-fork.63 Responses WS 续聊拒收与断连诊断（2026-12-28）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.63)从提交 [`a387ce9b`](https://github.com/Syh1906/axon-hub/commit/a387ce9b25567016f0d73f5f5c62b6e954ce2b20) 发布。[首次分支测试](https://github.com/Syh1906/axon-hub/actions/runs/52287964012)发现下游截止先于上游计时器时首次失败记录漏记执行风险，双站用例也在执行记录完成前读取上传信息。修订后同一发布提交的[测试](https://github.com/Syh1906/axon-hub/actions/runs/52290543240)、[构建](https://github.com/Syh1906/axon-hub/actions/runs/52290543513)、[静态检查](https://github.com/Syh1906/axon-hub/actions/runs/52290543425)和 [Go 漏洞检查](https://github.com/Syh1906/axon-hub/actions/runs/52290543448)均通过。

[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/52291933084)构建 Linux amd64、arm64 镜像，在 PostgreSQL 17 上验证启动。唯一附件 `release.json` 的 SHA-256 与 GitHub 记录一致。两站使用清单中的固定摘要 `sha256:61670b40ff67f61012f9413c9a2fd452c96a49f977552f5e82e07db88566493d`。

### 同步上游时核对

- [增量恢复](../internal/server/api/responses_replay_test.go)：同步时保留首帧 400、409 和无状态码的明确拒收判断。普通 HTTP 409 不作为未执行凭据。核对恢复前后两笔预算和原上游身份。
- [双站断连](../internal/server/api/responses_websocket_close_test.go)：写后 1011 不重放，隐藏错误文案后仍能区分上游断连。请求日志抽屉的「错误详情」使用执行失败记录中的 WS 诊断，与 HTTP 状态、正文存储和计费判据分开。
- [渠道验证](../internal/server/api/channel_websocket_test.go)：核对工具与推理输出、单次空输出不影响原验证期限，以及关闭连接后的实际回退。参见 [Codex 接入](zh/guides/codex-integration.md#websocket-与-http-回退)。

### 云悠与泉哥部署验收

两站依次从 fork.62 升级。下表使用北京时间。在途样本取自切换前 30 分钟内创建且采样时仍在等待或处理的请求。新请求从各站恢复健康起统计到 20:22:53。

| 站点 | 本机恢复健康 | 重建至健康 | 切换前在途样本 | 重建至健康期间新建 | 恢复后新请求 |
| --- | --- | ---: | --- | --- | --- |
| 云悠 | 20:18:39 | 2.620 秒 | 14 条取消 | 0 条 | 73 条完成、4 条处理中、2 条取消 |
| 泉哥 | 20:20:04 | 3.496 秒 | 3 条失败 | 2 条完成、1 条失败 | 28 条完成、3 条处理中、1 条取消 |

泉哥上述 4 条失败均为执行归属失效（`execution_owner_lost`）。系统已释放全部 4 笔预算预留，实际费用仍待核对。云悠取消的 14 条不能仅凭状态确定各自的取消原因。

泉哥恢复后至 20:22:53 的自然流量中，3 次增量请求收到首帧 409 明确拒收，均无前序事件、响应或用量字段。3 次原尝试均已释放预留，随后各按原渠道、模型、端点和凭据补全历史。20:23:03 复核时，3 次恢复均已完成并结算。该窗口内两站未记录 1011，未主动发起计费请求。

两站本机和公网健康接口均返回发布提交。各站核验 34 项首页资源，初始化、匿名鉴权和跨域预检通过。应用重启次数均为 0，PostgreSQL 持续运行。除镜像引用外，应用配置和资源限制保持不变。无需数据库迁移，未创建数据库备份。临时配置副本已清理，两站均保留 fork.62 供回退，自动回收了 fork.61。回退将失去首帧 409 恢复、新增的跨站防重保护和断连诊断。

## rc1-fork.62 Responses WebSocket 续聊与传输诊断（2026-12-28）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.62)从提交 [`417b4d6cb`](https://github.com/Syh1906/axon-hub/commit/417b4d6cbf52b7f195e2addd5481e28001e1ae81) 发布。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/52264384383)首次在 HTTP/2 并发上传用例失败，同一提交重跑失败任务后通过。[构建](https://github.com/Syh1906/axon-hub/actions/runs/52264384187)、[静态检查](https://github.com/Syh1906/axon-hub/actions/runs/52264384474)和 [Go 漏洞检查](https://github.com/Syh1906/axon-hub/actions/runs/52264384285)通过。

[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/52267861736)构建 Linux amd64、arm64 镜像，并在 PostgreSQL 17 上验证启动。唯一附件 `release.json` 的 SHA-256 与 GitHub 发布记录一致。两站按清单中的固定摘要 `sha256:19679a68af75d6ebe968d013f0b94ec700e8d2a7a5ef8bcc4637efa59635d08e` 部署。

[转发行为](zh/guides/codex-integration.md#websocket-与-http-回退)增加本地缓存、空闲期限、实例容量和连接保活设置。配置随系统设置备份。WS 本地恢复限于同一客户端连接和流，HTTP 续聊独立保留历史。逐次传输数据沿用执行记录的选择信息，旧记录不补算，无需数据库迁移。

同步上游时核对 [WS 入口](../internal/server/api/responses_websocket.go)的消息大小协商与分帧、[缓存回收](../internal/server/api/responses_websocket_cache_test.go)对排队请求和原生连接的保护，以及[双网关传输](../internal/server/api/responses_two_gateways_test.go)两端的字节数。检查历史缺失时没有向无状态渠道发送裸 ID。

[续聊拒收恢复](../internal/server/api/responses_replay_test.go)覆盖原生 WS 和 HTTP 输入前缀匹配。同步时核对首帧明确拒收才释放首笔预算并允许同来源全量恢复一次，两次执行分别保留传输记录。带响应或用量、非首帧报错及写后断连不得重放，串联两层网关也不能丢失这一限制。续聊失败没有最终用量时不得按次结算。业务拒收、流内限流和鉴权失败不得覆盖已有的 WS 验证结果，握手和管理探针仍按原策略处理。

### 云悠与泉哥部署验收

云悠、泉哥依次从 fork.61 升级。下表使用新加坡时间。在途样本取自切换前 30 分钟内创建且切换时仍在等待或处理的请求。两站从重建应用到本机恢复健康期间均未记录新请求。恢复后新请求统计至复核时，不能仅凭状态判断取消原因。

| 站点 | 本机恢复健康 | 重建耗时 | 切换前在途样本 | 恢复后新请求 | 复核时间 |
| --- | --- | ---: | --- | --- | --- |
| 云悠 | 17:47:07 | 2.477 秒 | 5 条取消 | 74 条完成、2 条失败、7 条处理中 | 17:50:36 |
| 泉哥 | 17:49:45 | 3.497 秒 | 10 条取消 | 30 条完成、1 条取消、6 条处理中 | 17:50:36 |

泉哥重建期间，云悠转发至泉哥的 2 条请求失败，均标记为可能已执行，未自动重发。另有 2 条遇到 502 后重试成功。泉哥恢复至复核时，云悠同一渠道已有 7 次执行完成。

两站本机和公网健康接口均返回发布版本和提交号。各站核验 34 项首页静态资源，初始化状态、匿名鉴权和跨域预检均符合预期。应用容器重启次数为 0，PostgreSQL 未重建。生产验收使用自然流量，未主动发送计费请求。本次短时采样不足以评估上游历史丢失率和自动恢复耗时。

本次无需数据库迁移，未创建数据库备份。除镜像引用外，应用配置和资源限制保持不变，未调整缓存参数。两站已更新发布清单和部署记录，清理临时配置副本，保留 fork.61 镜像用于回退。回退会失去新增的 WebSocket 设置和首帧明确拒收后的自动恢复。

## rc1-fork.61 密钥分组分页设置（2026-12-28）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.61)从提交 [`7cc367ef6`](https://github.com/Syh1906/axon-hub/commit/7cc367ef664e6c495b459dfbd37a38bcfa977aca) 发布。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/52218831648)、[构建](https://github.com/Syh1906/axon-hub/actions/runs/52218831748)、[静态检查](https://github.com/Syh1906/axon-hub/actions/runs/52218831683)和 [Go 漏洞检查](https://github.com/Syh1906/axon-hub/actions/runs/52218831806)通过。[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/52219791664)已验证镜像在 PostgreSQL 17 上启动。唯一附件 `release.json` 记录的镜像摘要与 GHCR 上的 Linux amd64、arm64 多架构清单摘要一致，均为 `sha256:bbf3c664f91e53bf8a36f43909b152f47f4fb12b3558340cfb2f5671b19a77f9`。

[密钥分组列表](../frontend/src/features/key-groups/index.tsx)默认每页从 20 个分组改为 50 个。[分页设置](zh/guides/self-usage.md#管理密钥分组)保存在当前浏览器，支持 1 到 100 的整数。列表查询显式传入每页数量，保留接口省略参数时的默认值和组内密钥分页规则。从 fork.60 升级无需数据库迁移或新增配置。

同步上游时，对照[分组查询](../internal/server/biz/api_key_management_query.go)核对输入范围，运行[分页偏好测试](../frontend/src/features/key-groups/page-size.test.mjs)检查回读和存储失败。保存自定义数量后应回到第一页并保留筛选和勾选。页底临时切换后，重新进入仍应按保存的数量分页。

本地用 53 个空分组验证分页。默认两页分别显示 50 和 3 个分组，保存 37 后分别显示 37 和 16 个。未测试满页非空分组同时展开的性能。

### 云悠与泉哥部署验收

两站的旧部署清单停留在 fork.58，运行容器、Compose 配置与内外健康接口均指向 fork.59。按实际运行版本依次升级至 fork.61，包含 [fork.60 的所有权与执行记录授权修复](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.60)。两站的发布清单和部署记录已更新，保留 fork.59 镜像用于回退。回退会失去上述授权修复和分页设置。

下表使用新加坡时间。在途样本取自切换前 30 分钟内创建且切换时仍在等待或处理的请求。另两列分别统计应用重建至本机恢复健康期间、恢复健康至复核期间创建的请求。状态取自复核时的记录，无法据此确定每次取消或失败的原因。

| 站点 | 本机恢复健康 | 重建耗时 | 切换前在途样本 | 重建期间新请求 | 恢复后新请求 | 复核时间 |
| --- | --- | ---: | --- | --- | --- | --- |
| 云悠 | 12:01:16 | 7.342 秒 | 12 条取消、1 条失败 | 10 条完成、1 条取消 | 105 条完成、10 条处理中 | 12:04:52 |
| 泉哥 | 12:03:58 | 6.984 秒 | 3 条取消、1 条失败、1 条处理中 | 3 条完成、1 条处理中 | 24 条完成、6 条处理中 | 12:04:54 |

两站本机和公网健康接口均返回发布版本与提交号。各站核验 35 项首页资源（含站点图标），初始化状态、匿名鉴权和跨域预检均符合预期。新应用容器重启次数为 0，PostgreSQL 和其他运行容器未重建，应用配置、代理配置和资源限制保持不变。生产验收使用自然流量，未主动发送计费请求。

本次无需数据库迁移，未创建数据库备份。两站临时保存的镜像引用和部署记录副本均已清理。站点地址、凭据和请求内容已从记录中排除。

## rc1-fork.59 文本请求余额检查与在途预留（2026-12-27）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.59)从提交 `df1e9ec6b` 发布，沿用 `v1.0.0-rc1` 基线。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/52113109279)、[构建](https://github.com/Syh1906/axon-hub/actions/runs/52113109298)、[静态检查](https://github.com/Syh1906/axon-hub/actions/runs/52113109315)和 [Go 漏洞检查](https://github.com/Syh1906/axon-hub/actions/runs/52113109352)通过。[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/52114259869)已验证镜像在 PostgreSQL 17 环境中启动。唯一附件 `release.json` 记录的镜像摘要与 GHCR 上的 Linux amd64、arm64 多架构清单一致，为 `sha256:2911617f8e3fb192b2fbc134b2c03ec624405bab38653c646fb0805de3403bc2`。

按 Token 计费的文本请求在余额为正且没有其他预留时，允许预估费用超过余额。已确定的固定费用仍须覆盖。系统按真实用量扣费，单笔超额没有固定上限。同步上游时按[金额预算维护检查表](#密钥与分组金额预算)复核。

本地已通过主模块 6 个相关包及独立 llm 模块的流水线和 Responses 测试。覆盖低余额大输出、同组并发、等待取消、迟到用量、WebSocket 拒收与视频任务。使用合成请求验证，未向收费上游发送测试请求。

云悠和泉哥依次从 fork.58 升级。下表使用新加坡时间。切换前在途样本取自此前 30 分钟内创建、采样时仍在等待或处理的请求。切换期间按应用开始重建至本机恢复健康之间创建的请求统计。恢复后的新请求统计至各站复核时刻。

| 站点 | 恢复健康 | 重建至健康 | 切换前在途请求结果 | 切换期间新请求 | 复核时间 | 恢复后新请求 |
| --- | --- | ---: | --- | --- | --- | --- |
| 云悠 | 21:26:35 | 3.035 秒 | 3 条取消 | 0 条 | 21:30:00 | 35 条完成、1 条处理中 |
| 泉哥 | 21:29:08 | 3.354 秒 | 1 条完成、1 条取消 | 3 条取消 | 21:30:04 | 18 条完成、3 条处理中 |

两站本机和公网均返回发布版本和提交号。每站通过 34 项首页资源检查、初始化状态、匿名鉴权和跨域预检。切换前在途及切换期间创建的请求未发现未释放的预算预留。泉哥恢复后有 6 笔 Astra 自然请求已结算并释放预留。云悠同期没有新预算账单。生产观察未验证低余额边界。

本次仅切换应用镜像，无需数据库迁移或新增配置。两站 PostgreSQL 容器、资源限制和业务配置保持不变。临时镜像配置副本已清理，未创建数据库备份。保留 fork.58 镜像用于回退，回退时保留已入账的实际费用。

## rc1-fork.58 分组月度摘要与消耗月榜提速（2026-12-25）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.58)从 `ba587e22a` 发布。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/51742728658)、构建、静态检查和 Go 漏洞检查通过。[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/51745341302)已验证镜像在 PostgreSQL 17 环境中启动。唯一附件 `release.json` 记录的镜像摘要与 GHCR 的 Linux amd64 和 arm64 多架构清单一致，为 `sha256:a4892c6db62352085ed1837e80995c53b30dbbcb59326450bfad3681b495303c`。

本版沿用 `v1.0.0-rc1` 基线。从 fork.56 或 fork.57 升级无需数据库迁移或升级报销插件。共享费用小时快照和分组费用统计使用版本 7，首次读取可能需要重算。

云悠和泉哥依次从 fork.56 切换到同一镜像。下表使用新加坡时间。在途请求统计切换前 30 分钟内创建且仍在等待或处理的请求。恢复后的新请求按本机健康检查通过至复核时刻统计。

| 站点 | 恢复健康 | 应用重建至健康 | 切换前在途请求及结果 | 复核时间 | 恢复后新请求 |
| --- | --- | ---: | --- | --- | --- |
| 云悠 | 15:21:00 | 7.102 秒 | 0 条 | 15:24:38 | 7 条完成、1 条取消、1 条处理中 |
| 泉哥 | 15:23:45 | 7.255 秒 | 7 条均取消 | 15:24:41 | 17 条完成、5 条处理中 |

两站本机和公网返回发布版本及提交号，每站核验了 34 项首页资源、初始化状态、匿名鉴权和跨域预检。PostgreSQL 容器、资源限制和业务配置保持不变。临时部署副本已清理，保留 fork.56 镜像用于回退。未创建数据库备份。生产验收使用自然流量，未测登录后的报销页面耗时。

同步上游时按[分组统计维护检查表](fork-maintenance-consumption.md#rc1-fork58-分组月度摘要与消耗月榜提速)核对历史快照失效、跨日金额精度、报表时区、项目权限和导出版本。密钥、用户和模型榜沿用原有金额计算方式。

## rc1-fork.57 潮闸重试选路和旧配置导入（2026-12-25）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.57)从 `5fc896390` 发布。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/51718049595)和[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/51719268495)通过，镜像已连接临时 PostgreSQL 完成启动和版本检查。唯一附件 `release.json` 中的镜像摘要与 GHCR 上的 Linux amd64 和 arm64 多架构清单一致，为 `sha256:c6ccb21db2526c48943f4d55235f98ce2d931919753d77333553c1b8106ed818`。

本版沿用 `v1.0.0-rc1` 基线。从 fork.56 升级无需数据库迁移。回退前备份规则并停用潮闸。

- 核对[潮闸市场要求](zh/development/plugins.md#潮闸模型熔断)。运行 [TestTidegateLifecycle](../internal/server/plugin/model_circuits_test.go) 和 [TestMarketSources](../internal/server/plugin/market_test.go)，确认潮闸与分组列表各自匹配所需能力，插件授权范围不变。
- 运行 [TestTidegateSkipUnavailablePrimariesOnRetry 和 TestTidegateCooldownDuringRetryDelay](../internal/server/orchestrator/tidegate_guard_test.go)，核对请求期间进入冷却或已有试探请求的主模型不占用切换次数，也不增加渠道选中次数。没有可用候选时保留上游错误。
- 运行 [TestPipeline_RetryDelayCancellation](../llm/pipeline/pipeline_retry_test.go)，核对潮闸分级切换在等待后选路，普通重试顺序保持不变。
- 运行 [TestTidegateBudgetStopBeforeRetryDelay 和 TestTidegateDispatchBudgetError](../internal/server/orchestrator/tidegate_guard_test.go)，核对本地预算和记账拒绝不计入熔断。全局拒绝立即返回，只拒绝当前候选时仍可切换。
- 运行[旧配置导入和回读测试](../frontend/src/features/plugins/model-circuits.test.mjs)，核对 `stateDir: null` 和字段名大小写兼容性。

## rc1-fork.56 密钥分组列表插件列与快捷编辑（2026-12-25）

[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.56)从 `aef4fc932` 发布。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/51711132925)和[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/51712198262)通过。Linux amd64 和 arm64 共用镜像摘要 `sha256:2fd5226be52c3430db2400830821a525f56ef427ab3bb08ed95711372fc2987b`。

本版沿用 `v1.0.0-rc1` 基线。宿主提供[列表展示和快捷编辑](zh/development/plugins.md#在分组列表中编辑)能力。升级后保留原有插件和授权，新增的列表展示权限需由站点所有者授予。

- 同步上游时核对[分组列表查询](../internal/server/gql/key_management.resolvers.go)仅向获准查看该项目分组的用户展示当前页的插件字段。未授权 `show_group_list` 时不读取列表配置，授权后也不查询月度消费。
- 运行 [TestGroupColumnPermissions](../internal/server/plugin/group_report_test.go) 和 [TestPluginGroupGraphQL](../internal/server/gql/plugin_group_test.go)，核对同一插件按字段名绑定浮窗、列表只读授权、保存回读和停用。检查[分组页](../frontend/src/features/key-groups/index.tsx)的单组快捷编辑与跨页批量选择。
- 用[分组缓存测试](../frontend/src/features/key-groups/management-refresh.test.mjs)检查插件变更后立即返回列表的结果。单组配置异常时，仅该组的插件单元格显示「暂不可用」。
- 先升级宿主，再升级使用 `key-group.columns` 或 `popover` 的插件。用 [TestMarketSources](../internal/server/plugin/market_test.go) 核对市场按 `show_group_list` 筛选版本，旧宿主仍能选到兼容版本。回退到不支持这些声明的宿主前，先备份配置并移除相关插件。无需数据库迁移。

## rc1-fork.55 潮闸模型熔断（2026-12-25）

本版沿用 `v1.0.0-rc1` 基线。从 fork.54 升级无需迁移数据库。宿主接入 [xxy985 贡献的 Tidegate](https://github.com/Syh1906/axon-hub-plugins/pull/1)，插件包由独立市场发布。回退到 fork.54 前先备份规则、停用并删除潮闸插件。

- 同步上游时核对[插件加载与授权](../internal/server/plugin/model_circuits.go)和[市场版本筛选](../internal/server/plugin/market.go)。运行 [TestTidegateLifecycle](../internal/server/plugin/model_circuits_test.go)，确认安装后默认停用，只有站点所有者可修改规则，等效配置和兼容升级保留冷却状态。
- 核对[请求编排](../internal/server/orchestrator/tidegate_adapter.go)与宿主选路、重试和流式结算的顺序。运行 [TestTidegate 系列测试](../internal/server/orchestrator/tidegate_guard_test.go)，确认只使用已有候选，主模型分别计数，冷却结束只允许一次并发试探，本地跳过不会覆盖上游结果。
- 在[插件详情](../frontend/src/features/plugins/components/plugin-detail-sheet.tsx)核对旧配置导入、保存回读、取消和停用。状态只展示当前进程的计数与冷却时间，旧配置中的 `stateDir` 不会传给宿主。

## rc1-fork.54 分组用量摘要查询与金额精度（2026-12-25）

本版沿用 `v1.0.0-rc1` 基线，提供 Linux amd64、arm64 镜像和固定摘要清单 `release.json`。从 fork.53 升级无需数据库迁移、插件升级或新增配置。回退时可切回 fork.53 镜像。

- [分组月度摘要](../internal/server/biz/managed_group_usage.go)在一次查询中汇总项目内的在线和归档请求，只向调用方返回获准查看的分组。同步上游时核对计费规则与月榜一致，摘要不读取模型执行明细。
- 运行 [TestManagedGroupMonthReadsOnlyBillingFacts](../internal/server/biz/consumption_pricing_test.go)，核对重试、缺价、归档和零费用。重复读取应命中摘要缓存，完整月榜仍应包含模型明细。
- PostgreSQL 按十进制累加摘要金额。运行 [TestManagedGroupMonthDecimalCostsPostgres](../internal/server/biz/consumption_pricing_test.go)，核对同组大额与小额账单混合时，摘要和月榜按八位小数取值的结果。
- [摘要缓存](../internal/server/biz/consumption.go)使用主库中的项目分组修订号。运行 [TestPluginGroupReadAfterWrite](../internal/server/gql/plugin_group_test.go)，核对读副本滞后、移组前后更新时间相同时两个分组的费用。

## rc1-fork.53 双来源插件市场与密钥分组扩展（2026-12-24）

本版沿用 `v1.0.0-rc1` 基线。从 fork.52 升级无需数据库迁移或新增必填配置。宿主与业务插件独立发布，升级宿主不会自动安装插件。

### 独立插件仓库与双来源市场

- 同步上游时保留 [`.gitmodules`](../.gitmodules) 中的 `plugins/market`、对应的提交指针和 [Docker 排除规则](../.dockerignore)。核对[按需拉取](../plugins/README.md#联调独立仓库的插件)能检出指定提交。宿主运行和镜像构建均不依赖该目录。
- [独立插件仓库](https://github.com/Syh1906/axon-hub-plugins)维护自己的索引和版本包。上游的 `plugins/registry.json` 和 `plugins/examples` 继续随上游同步。
- [市场服务](../internal/server/plugin/market.go)按来源缓存索引。同步后核对 `pluginMarket` 仍只返回上游，`pluginMarketCatalog` 只需一次请求就能显示两方条目和失败来源。分别断开任一来源，用原有刷新入口验证恢复。
- 检查 `syh1906.` 标识和独立仓库附件地址的限制。升级预览和确认都应携带原来源。已安装包的版本或摘要与该来源的历史记录不符时，禁止通过独立来源覆盖。回归用例见 [TestMarketSources](../internal/server/plugin/market_test.go) 和 [TestPluginMarket](../internal/server/gql/plugin_resolver_test.go)。不新增数据库字段。

### 密钥分组插件扩展

- [分组扩展](zh/development/plugins.md#密钥分组扩展)沿用插件包、授权、弹窗和存储表。同步上游时检查 `internal/objects/plugin*.go` 的清单校验、`internal/server/plugin` 的授权和升级预览、GraphQL 字段与前端桥接。未授权时不显示入口，也不读取配置或执行报表脚本。
- 核对单组与批量操作只写当前项目选中组。备份包含系统配置和密钥分组时，按项目和分组名称重建对应关系，无法唯一匹配的记录保持停用。无需新增数据库表。旧版本无法识别新清单字段，回退前应备份并移除使用新字段的插件。
- 核对管理分组用量、分组费用月榜及其 Excel 导出使用同一计算入口。检查跨页版本变化、导出前停用、同名组和空组。用[分组参考值示例](../plugins/examples/group-reference/manifest.json)和[接口及工作簿测试](../internal/server/gql/plugin_group_test.go)核对，模型明细不重复写入分组列。
- 同步后核对 `summaryDetailOf` 和 `highlightPositive` 仅影响用量摘要，未声明时各指标保持独立。检查 `exportLocale` 与工作簿表头使用同一语言。

## rc1-fork.52 分组固定额度与低余额请求预估（2026-12-24）

本版沿用 `v1.0.0-rc1` 基线，提供 Linux amd64、arm64 镜像和固定摘要清单 `release.json`。从 fork.51 升级时自动补充两个账本字段，无需新增必填配置。

- [API 密钥分组](#api-密钥分组)记录固定额度的默认值、备份兼容和跨重置结算规则。旧实例无法保留新的账户状态，启用固定额度或单把密钥不限额后，回退前须核对余额、在途请求和已结算的固定支出。
- [密钥与分组金额预算](#密钥与分组金额预算)记录低余额时的预留规则。回归时分别验证明确指定输出上限、未指定上限和续聊重估，核对最终费用只入账一次。

## rc1-fork.51 正则关联的数字后缀排序（2026-12-23）

- 开启「版本较新优先」后，三种正则关联在同一渠道、同一规则内先比较 `version`，再比较可选的 `versionSuffix`。未命名的后缀保持原有顺序。配置仍保存在正则表达式中，无需迁移或新增 GraphQL 字段。[配置示例](zh/guides/model-management.md#正则关联中的版本较新优先)
- 同步上游时核对 `internal/pkg/xregexp/match.go` 的命名组读取和 `internal/server/biz/model_association_order.go` 的排序。检查预览与选路是否一致、缺少可选后缀与捕获空串是否分开处理，以及只改分组名后关联缓存是否失效。

## rc1-fork.50 交易回执、顺序重试与协议目录（2026-12-22）

- 升级时由 Ent 为 `requests` 增加可空的 `correlation_id`，为 `usage_logs` 增加可空的 `execution_id`。历史行保留空值。同步上游时核对 `requests_by_api_key_correlation_id` 唯一索引和用量日志的执行编号写入。
- 调用方用 `X-Billing-Transaction-Id` 标识单笔请求。该请求头不随请求自动转发给供应商。同一 API Key 重复使用同一交易编号返回 409。用原 Key 查询 `GET /v1/billing/receipts/:correlation_id`，查不到该笔交易时返回 404。回执只取最终采用的那次执行的用量。收到 `confirmed=false` 时继续按原编号查询，避免重复发送推理请求。
- 带交易编号的请求在服务等级和渠道优先级相同时优先选择原生协议。只有能确认请求未发出或上游明确拒收时才允许顺序重试。上传后超时、响应中断或解析失败且执行结果不明时停止重试。按量计费的 HTTP 流在客户端断开且尚未确认交付结束时停止读取。
- 系统重试设置中的 `hedgeEnabled` 默认关闭，适用于标题生成等并发备用请求。同步时分别检查并发备用和顺序切换，避免重新启用并发调用。
- `GET /v1/models?include_protocols=1` 按调用方可用渠道返回已配置模型卡片的聊天型号。`supported_protocols` 列出无条件可用的协议，`conditional_protocols` 列出仅在特定条件下可用的协议。`protocol_conditions` 按协议列出可公开的备选条件，不公开内部请求头规则。官方报价摘要采用美元每百万 Token，阶梯价只展示首档。

## rc1-fork.49 Gemini 生图模型列表（2026-12-22）

本版沿用 `looplj/axonhub` 的 `v1.0.0-rc1` 基线。精简正式版提供 Linux amd64、arm64 镜像和 `release.json`。从 fork.48 升级无需数据库迁移或新增必填配置。

[模型列表修复](https://github.com/Syh1906/axon-hub/commit/66b70ca876464982140390f260c9cf36d82d203e)保留原有请求选路。本地模拟上游验证了 OpenAI 和 Gemini 列表及单模型查询。允许访问生图渠道的密钥可见 Nano Banana 2.1 和 3，受限密钥看不到这两个模型。混合渠道的图片编辑请求保留原路径和蒙版。同步检查见[模型入口校验与渠道分发](#模型入口校验与渠道分发)。

## rc1-fork.48 Responses WebSocket 会话头一致性（2026-12-22）

本版沿用 `looplj/axonhub` 的 `v1.0.0-rc1` 基线。精简正式版提供 Linux amd64、arm64 镜像和 `release.json`。从 fork.47 升级无需数据库迁移或新增必填配置。

客户端和上游都使用 WebSocket 时，网关只在上游握手中统一同一条流的会话标识。同步上游时用 `TestResponsesDisconnectReleasesOwnedLeases` 核对每条流的会话头只有一个值、不同流的 ID 互相独立，关闭一条流后另一条仍可续接。用 `TestResponsesSessionHeadersOnHTTPFallback` 核对 HTTP 客户端转接 WebSocket 和握手失败回退 HTTP 时的会话头。参见 [WebSocket 与 HTTP 回退](zh/guides/codex-integration.md#websocket-与-http-回退)。

## rc1-fork.47 Responses 同会话并发与推理进度（2026-12-21）

本版沿用 `looplj/axonhub` 的 `v1.0.0-rc1` 基线。精简正式版提供 Linux amd64、arm64 镜像和 `release.json`。从 fork.46 升级无需数据库迁移或新增必填配置。

HTTP 客户端并发提交完整历史时，后台压缩和完成检查可能占住同一条上游 WebSocket。支持独立请求的端点可使用两条额外连接，显式续接按连接代次和响应编号定位。同步上游时用 `TestWebSocketColdSessionSharesHandshakes`、`TestWebSocketParallelFullHistory` 和 `TestWebSocketBusySessionKeepsSerialBoundaries` 核对握手次数、并发上限、等待取消和原连接续接。

两台 AxonHub 协商后可在正文前报告推理开始。同步上游时保留控制帧与业务帧的隔离，用 `TestResponsesWebSocketPeerReasoningBeforeContent`、`TestWebSocketPeerRetryDuringFirstReplyInspection` 和 `TestUnconfirmedPeerReasoningDoesNotCommitAttempt` 核对首段检查期间的进度、重试时撤销提示和最终计时。参见 [WebSocket 与 HTTP 回退](zh/guides/codex-integration.md#websocket-与-http-回退)。

## rc1-fork.46 上游冷却与最终错误回复规则（2026-12-19）

本版沿用 `looplj/axonhub` 的 `v1.0.0-rc1` 基线。精简正式版提供 Linux amd64、arm64 镜像和 `release.json`。从 fork.45 升级无需数据库迁移或新增必填配置。

上游要求冷却且没有可用备用渠道时，网关按当前渠道的[最终错误回复规则](zh/guides/channel-management.md#区分上游限流和密钥额度不足)处理 `channel_upstream_cooldown`。同步上游时保留冷却检查前的规则加载顺序和重试结束后的错误改写时机。用 `TestChannelCooldownUsesFinalReplyRule` 核对首次限流与后续拦截的客户端响应、执行来源和冷却截止时间。

Codex 标题请求的各个渠道尝试结束后，最终错误规则仍以整笔请求的取消状态为准。用 `TestTitleHedgeFinalLimitRule` 检查两条渠道均返回 429 或均处于冷却期时的响应与规则命中记录。

## rc1-fork.45 额度重置、Codex 持续推理与工具和媒体输入（2026-12-18）

本版沿用 `looplj/axonhub` 的 `v1.0.0-rc1` 基线。精简正式版提供 Linux amd64、arm64 镜像和 `release.json`。从 fork.44 升级无需数据库迁移或新增必填配置。

[按周期重置额度](zh/guides/self-usage.md#重置分组或密钥额度)默认保留原刷新时间。所有计费实例升级后再启用跳过一次刷新或重新计时。旧版无法识别新计划，回退前需核对[密钥与分组金额预算](#密钥与分组金额预算)中的周期状态。

[Responses 聚合器](../llm/transformer/openai/responses/aggregator.go)与[续聊历史](../llm/transformer/openai/responses/history_output.go)按条目身份补齐终态缺项，保留搜索对象、自定义工具文本、命名空间和加密字段。Codex 和 WebSocket 为非流式客户端聚合上游事件时逐条处理。缺少真实终态或无法安全补齐调用时，聚合器会阻止自动重发。结算沿用原执行的最终用量、服务档位和经确认的上游网关计费档位。

同步上游时核对[实际模型与协议选择](../internal/server/orchestrator/channel_protocol.go)和[工具限制](../llm/conversion.go)。适用模型和排查步骤见 [Codex 集成指南](zh/guides/codex-integration.md#原生工具调用与选路)。

- [Claude Code 工具搜索和媒体输入](zh/guides/codex-integration.md#claude-code-工具搜索和媒体输入)默认关闭。同步时核对渠道转换选项、全局暂停、GraphQL 回读和文件接口的独立认证。用 `TestClientSearchBridge`、`TestNativeMediaContinuation`、`TestNativeMediaGrant` 检查延迟定义、父响应和最终文件来源。标准 API Key 渠道的原生文件授权同时绑定 `upstream_ref` 与 `key_ref`。
- [本地 MP4 读取](../internal/server/orchestrator/video_read.go)复用单次请求和逐轮执行。用 `TestVideoReadGateway` 检查上传次数、逐轮费用、Key 配额、错误后的清理及停用行为。文件只在[实例内存](../internal/server/videoread/store.go)暂存，远端会话与远端文件的生命周期不同。用 `TestVideoReadFilterBeforeRetryLimit` 和 `TestChannelResolver_CodexVideoReadEligible` 核对调度和弹窗使用同一套渠道资格判断。
- 内置 [0.177.3 快照清单](../internal/server/biz/codexdata/manifest.json)与 Codex 缺省出站版本同步更新。用 `TestCodexSnapshotsBundledAndArchive` 和 `TestCodexAstraCapabilitiesFollowVisibleRoutes` 检查客户端版本、混合渠道和旧快照回退。
- 用 `TestStandaloneContextRoundTrip`、`TestResponsesWebSocketWarmupReturnsIDAndMergesContinuation` 和 `TestRestoredRequestKeepsOnlyHistoryMessages` 核对独立通知、声明 ID 和恢复后的消息边界。
- 用 `TestCodexOfficialAddressSelection` 核对渠道基础地址、旧版别名与实际出口。用 `TestCodexAstraEffortsMatchDispatch` 和 `TestResponsesReasoningFinalOverrides` 核对渠道映射后的档位与最终正文。
- 用 `TestHTTPPreviousChannelRemovedFromKeyProfile` 检查换渠道后能否恢复 Page 原始通知。
- 用 `TestResponsesReasoningAtDispatch` 和 `TestReasoningDeadlineTerminal` 检查三轮档位映射、执行记录和过期原因。核对[推理设置](../llm/transformer/openai/responses/reasoning_effort.go)与[发送前校验](../internal/server/orchestrator/reasoning_effort.go)时，区分客户端预设、实际发出的配置和上游终态。
- 用 `TestResponsesStatelessReasoningReplay` 和 `TestResponsesCompactReasoningHistory` 检查无状态续聊与压缩时的条目顺序、加密推理和期限。
- 用 `TestNativeToolsUseMappedModel`、`TestResponsesDisabledTools` 和 `TestConversionPreservesAllowedTools` 检查模型别名、渠道权限和跨协议工具限制。
- 用 `TestResponsesNativeToolTransports`、`TestResponsesToolOutputConsistency` 和 `TestResponsesNativeToolHistory` 检查 HTTP、WebSocket 双向组合、分项恢复和续聊。
- 用 `TestNativeToolAggregation` 和 `TestSparseMessagePhaseAndRole` 检查精简终态与续聊历史中的正文、角色和消息阶段。
- 用 `TestFunctionArgumentCompletion` 核对普通函数的等价 JSON 参数。自定义工具输入按原文核对。
- 用 `TestRequestHookPreservesResponsesHistory` 和 `TestRequestHookPreservesCompactInput` 检查插件改写或重放后，消息阶段、独立通知和媒体能否随原消息保留。
- 用 `TestDetectRequestContentFeaturesResponsesMedia` 检查普通请求与压缩请求的音视频选路。用 `TestAnthropicNativeToolsSelector_SearchWithMultipleMappedModels` 核对同一别名映射到多个实际模型时的工具搜索资格。
- 用 `TestResponsesSparseSearchDoesNotRetry` 和 `TestResponsesInvalidToolKeepsFinalUsage` 检查执行次数、用量和金额。

回退前先停止向旧版分配依赖新增工具、媒体或持续推理的请求，保留原始历史。无法安全恢复续聊时，请客户端提交完整输入。

## rc1-fork.44 后台清理超时与增量清理（2026-12-17）

本版沿用 `looplj/axonhub` 的 `v1.0.0-rc1` 基线。相对 fork.43，[后台清理修复](https://github.com/Syh1906/axon-hub/commit/2faa9478)优化请求和执行记录分页、分批归档与超时恢复，增加扫描进度和历史补查。沿用原任务记录和保留策略，无需数据库迁移或新增必填配置。精简正式版提供 Linux amd64、arm64 镜像和 `release.json`。

同步时按[后台清理维护项](#后台清理与长期存储维护)检查查询计划和数据保护。用 `TestCleanupBoundsExecutionArchivesBeforeDeletingDetails` 核对归档限量，用 `TestCleanupPausesAfterRepeatedDatabaseContention` 核对持续繁忙时的暂停与恢复。回切 fork.43 可恢复旧版应用行为，但旧版不维护新增的扫描范围和退让计数，已清理的数据无法随镜像回切恢复。

## rc1-fork.43 模型发现、流式转换与中断结算（2026-12-17）

本版沿用 `looplj/axonhub` 的 `v1.0.0-rc1` 基线。相对 fork.42，包含 [New API 的 Gemini 中断结算](https://github.com/Syh1906/axon-hub/commit/a88935dc)、[OMP 模型发现](https://github.com/Syh1906/axon-hub/commit/b464f720)、[Gemini 流式与工具兼容](https://github.com/Syh1906/axon-hub/commit/2fb120d7)和[多协议思考转换](https://github.com/Syh1906/axon-hub/commit/8527aaf4)。无需数据库迁移或新增必填配置。精简正式版仅提供双架构镜像和 `release.json`。

同步时用 `TestGeminiNativeLevelChannelMapping` 核查原生档位映射，用 `TestReasoningAddedOrderAndLateSignaturesAfterText` 核查正文与签名交错时的输出顺序。`TestRedactedThinkingHistoryKeepsBlockOrder` 和 `TestStreamingRedactedThinkingOnly` 分别覆盖工具结果与加密块的回传顺序、仅含加密块的 Messages 响应。旧镜像可用于应用回退，已完成的用量结算不会撤销。

## OMP 模型发现与 Gemini 协议兼容

- [模型发现](../internal/server/api/model_discovery.go)沿用当前项目和密钥的可见模型、别名及渠道映射。同步 [ChouUn 4106842f](https://github.com/ChouUn/axon-hub/commit/4106842f) 时，核对 [OpenAI 默认列表和字段选择](zh/api-reference/openai-api.md#默认模型列表)、[Messages 全量请求头和游标优先级](zh/api-reference/anthropic-api.md#支持的端点)、[Contents 的两条发现路径](zh/api-reference/gemini-api.md#支持的端点)。保留原生分页、Gemini 原生列表和 OpenAI 单模型详情的默认行为。
- [Gemini 流式转换](../llm/transformer/gemini/inbound_stream.go)按候选处理独立结束帧和用量。`tool_calls` 结束时无参数调用发送空对象，截断参数报错。核对 [ChouUn 9d6e6c33](https://github.com/ChouUn/axon-hub/commit/9d6e6c33) 和 [looplj f1e20434](https://github.com/looplj/axonhub/commit/f1e20434) 时，保留原生分片顺序、独立签名以及 Chat 同帧的引用、结束原因和用量。
- [引用转换](../llm/transformer/gemini/citations.go)和[增量聚合](../llm/transformer/gemini/aggregator.go)兼容 [ChouUn 7d68fb0b](https://github.com/ChouUn/axon-hub/commit/7d68fb0b) 和 [f3329a5e](https://github.com/ChouUn/axon-hub/commit/f3329a5e)。核对中文偏移、多段正文、同网址不同区间和非连续候选编号。用[流式集成测试](../internal/server/orchestrator/orchestrator_streaming_test.go)检查客户端、请求记录和渠道执行记录。
- 转换请求时核对 [零思考预算](https://github.com/looplj/axonhub/commit/f2a04f0a)、[工具参数的字符串整数](https://github.com/looplj/axonhub/commit/a4f0765a)、[嵌套 additionalProperties](https://github.com/looplj/axonhub/commit/7c77b0b6) 和 [Gemini、Anthropic 空文本块](https://github.com/looplj/axonhub/commit/e3822d40)。两处 `xjson` 的子 Schema 遍历规则需保持一致。
- 同步 [Gemini 思考参数适配](https://github.com/looplj/axonhub/commit/7771e869) 时，按[实际型号](zh/api-reference/gemini-api.md#思考参数)核对预算、档位和摘要开关。保留自定义型号的显式设置，用[跨渠道测试](../llm/transformer/gemini/thinking_outbound_test.go)和 `TestGeminiThinkingAfterChannelMapping` 核对原生、OpenAI 兼容和 Antigravity 请求。
- 同步 [Responses 增量思考](https://github.com/looplj/axonhub/commit/cd252cae) 时，核对[每段思考和签名](../llm/transformer/openai/responses/inbound_stream_test.go)的 `item_id` 和输出顺序，确保工具参数在思考分片之后仍可继续接收。用 `TestPassThroughResponsesStream_DeepSeekReasoningDoesNotDeadlock` 检查透传时每段思考的交付时机。
- 同步 [Anthropic 加密思考块](https://github.com/looplj/axonhub/commit/4003a115) 时，用 [TestStreamRedactedThinkingRoundTrip](../llm/transformer/anthropic/outbound_stream_test.go) 检查 `redacted_thinking` 在流式转换、聚合和下一轮 Messages 请求中的数据及顺序。

## New API 的 Gemini 流中断结算

客户端在等待响应头或接收内容时断开，上游可能已收取输入费用。Gemini 原生流与 Sub2API HTTP Responses 流共用[中断结算机制](zh/guides/cost-tracking.md#流式响应)。

同步上游时核对以下行为。

- `TestResponsesMeterHTTPBilling` 覆盖取消与终帧先后到达、多候选分别结束、断开后禁止重发和预算释放。
- `TestGeminiMeterUpstreamDisconnect` 和 `TestGeminiMeterDisconnectDuringReplyInspection` 核对上游断流与首段回复检查出错时的请求状态、执行价格和记账次数。
- llm 模块的 `TestStreamUsageTracker` 和 `TestStreamUsageWaitsForDistinctCandidates` 核对候选编号去重、分开发送的用量、矛盾计数和整数溢出。

## rc1-fork.40 Go 安全更新

[分支安全检查](https://github.com/Syh1906/axon-hub/actions/runs/48948085064)报告了 Go 标准库和网络依赖的安全问题。根模块、构建镜像、辅助工具和安全检查统一使用 [Go 1.27.5](https://go.dev/doc/devel/release#go1.27.5)，独立 llm 模块最低版本为 1.26.12。根模块、llm 与 schema 工具同步 [golang.org/x/net 0.64.0](https://pkg.go.dev/vuln/GO-2026-7052) 及其要求的依赖。同步上游时核对上述版本和两个模块的安全检查结果。

## rc1-fork.38 全历史用量和消耗累计

项目用量与管理排行榜的「全部」可分别切换到后台已发布的完整榜单，默认沿用日期汇总。维护重点是补账与移组后的历史归属、累计保留、入账开销，以及翻页和导出在回退时的版本一致性。[统计维护记录](fork-maintenance-consumption.md#rc1-fork38-全历史用量和消耗累计)

## rc1-fork.37 后台字体本地加载（2026-12-09）

云悠和泉哥已从 fork.36 更新到 [fork.37 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.37)。两站生产请求列表均已在屏蔽外部字体服务时验证同源字体加载和实际字形。[双站部署记录](zh/development/release.md#fork37-后台字体本地加载2026-12-09)

Inter 和 JetBrains Mono 随前端静态资源分发。同步上游时，核对主题默认字体、字体菜单与样式表使用同一字体名称，并保留字体许可证。本地使用请求列表组件验收，在禁用外部字体服务的浅色 Claude 主题下，英文渠道名使用 Inter，模型名和价格使用 JetBrains Mono。手动切换系统字体和刷新后回读均已验证。

## rc1-fork.36 可配置的上游回复规则（2026-12-09）

云悠和泉哥已从 fork.35 更新到 [fork.36 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.36)，两站的本机及公网健康检查、前端模块和恢复后的请求均已核验。Gemini 示例按需启用。[双站部署记录](zh/development/release.md#fork36-可配置的上游回复规则2026-12-09)

全局和渠道级规则可在响应到达、首段输出、流式事件、重试决策和最终错误阶段检查回复。同步上游时核对普通转发和原生透传的执行顺序、首段分片的暂存与释放、协议错误输出、重试停止条件和请求执行记录。配置复用现有系统设置表。[渠道配置指南](zh/guides/channel-management.md#拦截上游当作正常回复发送的错误)

## rc1-fork.35 渠道余额刷新（2026-12-08）

云悠和泉哥已从 fork.34 更新到 [fork.35 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.35)，本机与公网版本均已核验。本版无需数据库迁移。双站镜像摘要、恢复健康耗时和在途请求结果见[部署记录](zh/development/release.md#fork35-渠道余额刷新2026-12-08)。

渠道列表和上游明细的整渠道余额查询只使用已启用且已关联账号的 Key。后端处理每把 Key 时再次核对当前配置。同步上游时核对刷新途中停用或解绑的 Key 会被跳过、保留旧金额时提示部分结果，以及独立的上游识别和逐 Key 查询入口。[渠道管理](zh/guides/channel-management.md#查询上游余额与跟随倍率)

## rc1-fork.34 请求中断与会话解绑（2026-12-07）

请求列表、详情页和抽屉共用两个操作。升级后请求表新增可空的 `routing_thread_id`，历史行保留空值。同步上游时核对项目写权限、中断的作用范围与用量结算、同一追踪跨线程复用以及解绑后旧请求写回。验收覆盖真实页面并发中断、SQLite 重复升级、音频和 WebSocket 输出。[请求日志维护记录](zh/development/request-log-diagnostics.md#请求中断与会话解绑) 云悠和泉哥已从 fork.33 升级，公网版本及请求表升级均已核验。[镜像摘要、切换影响和回退说明](zh/development/release.md#fork34-请求中断与会话解绑2026-12-07)

## rc1-fork.33 排行榜 Excel 导出与历史渠道榜提速（2026-12-03）

管理区按当前榜单的筛选和排序导出全部匹配结果或前 N 名，可附入选对象的模型明细。两张表合计最多 50,000 行，沿用系统级排行榜权限和数据库结构。历史渠道榜复用有效的旧日汇总，只补算已删除渠道，缺少旧汇总时合并读取剩余小时。[导出说明](zh/guides/cost-tracking.md) · [实现与性能对照](fork-maintenance-consumption.md)

12 月 3 日 17:31（新加坡时间），[fork.33 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.33)发布，源码为 `f7db7bb11d142ca42f61ed2210f1bf226fe54a07`。维护分支测试、构建、静态检查和 Go 漏洞检查通过。发布流程完成 Linux amd64、arm64 镜像构建和 PostgreSQL 17 启动验证。两站依次从 fork.32 切至清单摘要 `sha256:7aa041f2a857412b047fc05eedef8550071bd5a6c99ae7ef37bef2a7cafa75fd`。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/47074246603) · [发布流程](https://github.com/Syh1906/axon-hub/actions/runs/47075618793)

| 站点 | 本机恢复健康时间 | 应用重建至健康 | 切换前采样到的在途请求及结果 | 恢复后至验收时的新请求 |
| --- | --- | ---: | --- | --- |
| 云悠 | 17:32:59 | 7.221 秒 | 1 条取消 | 截至 17:33:33，1 条完成、1 条处理中 |
| 泉哥 | 17:35:13 | 7.427 秒 | 1 条完成、7 条取消、1 条失败 | 截至 17:35:21，1 条完成、7 条处理中 |

两站本机及公网均返回发布提交。首页、前端脚本和样式可访问，未登录调用排行榜导出均返回 401。两站的 PostgreSQL 容器及启动时间与切换前一致。本轮临时配置已清除，保留 fork.32 镜像用于应用回退。Excel 内容和 50,000 行写表已在本地验证，生产验收未测登录后的整榜下载或历史榜整页首载耗时。

## rc1-fork.32 已删除渠道的历史消耗与上游余额刷新（2026-12-03）

删除渠道后，消耗榜与缓存榜保留仍能归到该渠道的请求、金额和模型明细。升级后首次查看历史日期时，旧版漏掉已删除渠道的汇总会按新口径重算。本地 SQLite 回归覆盖单删、批删、旧空榜、在线与归档数据，以及跨渠道重试的计费金额和渠道成本。[统计说明](zh/development/consumption-statistics.md)

已识别渠道的余额请求可使用单 Key 剩余查询时间，独立于倍率接口等待。首次识别时复用同一把 Key 返回的余额。渠道列表刷新继续读取今日用量，账号和 Key 设置操作只更新上游信息。升级无需数据库迁移。维护时核对慢余额、同一账号多 Key 隔离，以及同批渠道连续刷新用量。[渠道管理](zh/guides/channel-management.md#查询上游余额与跟随倍率)

12 月 3 日 14:33（新加坡时间），[fork.32 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.32)发布。源码提交 `db6289909af599b49a2005ccbaa8eac3f24325e9` 已通过[维护分支测试](https://github.com/Syh1906/axon-hub/actions/runs/47048581709)、构建、静态检查及 Go 漏洞检查。[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/47049898495)完成 Linux amd64、arm64 镜像构建和 PostgreSQL 17 启动验证。云悠、泉哥均从 fork.31 切换至发布清单的固定摘要 `sha256:d9efecf8cb4af7a0b071a601542c5f04f97f0034da82b778841826e9736452ac`。

| 站点 | 应用重建至本机健康 | 切换前采样到的在途请求 | 恢复健康后至验收时的请求 |
|---|---:|---|---|
| 云悠 | 4.793 秒 | 0 条 | 截至 14:35:06，未观察到新请求 |
| 泉哥 | 2.924 秒 | 5 条，随后均显示取消 | 截至 14:36:22，14 条完成、4 条处理中，新增 14 条正金额用量记录 |

两站本机和公网均返回目标版本、提交及健康状态，首页引用的 34 项静态资源逐站通过检查，匿名访问模型接口均返回 401。两站 PostgreSQL 容器持续运行，应用意外重启均为 0。每站各抽查一笔升级前的账单，渠道编号、Token 数和两种金额均一致。删除渠道后的历史排行由发布前回归覆盖，生产抽样取自未删除的渠道。临时配置副本已清理，旧版镜像保留用于回退；本次未创建数据库备份。

## rc1-fork.31 中断请求结算、浏览器内存与后台刷新（2026-11-30）

同步上游时复核取消后的计费、重试和页面刷新。该版的发布提交、两站部署数据与维护检查见[请求日志维护记录](zh/development/request-log-diagnostics.md#fork31-中断结算与上线记录)。

## rc1-fork.30 用量周期切换、渠道今日用量与旧账补算（2026-11-29）

用量统计和消耗排行榜合批读取相邻小时，浏览器复用已核对的日期和同版榜单。隔离 PostgreSQL 16 用 18 万条模拟请求验证了周、月、全部六个场景的请求数和费用；浏览器验证了已覆盖周期间切换零新增统计请求。另有 SQLite 回归覆盖构建全榜期间补录更早记录的情况。[统计说明](zh/development/consumption-statistics.md)

渠道页在同一只读快照中汇总用量和模型明细。新账单随计价保存已知标准费用，后台只对当天旧账分批写回，保留已完成批次。同步上游时核对账单归属日期、缺价和零倍率、更正价格时的并发写入，以及浮层打开时的额外请求。[统计说明](zh/development/consumption-statistics.md)

隔离 PostgreSQL 17.11 中，当天 3 万笔请求含 27,500 笔待补算旧账，另有 16 万笔历史请求。按 CI 配置复测，首次读取耗时 0.86 秒，后台补齐后清空统计缓存再读耗时 0.66 秒。计时范围为服务端统计调用。相对 fork.29 无新增数据库结构或配置。

云悠、泉哥已从 fork.29 升级至 [fork.30 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.30)。两站运行提交 `6936d147`，镜像固定摘要为 `sha256:d40421bcafe289a28cd9e9dfb57f9510ed842ece3c9ddcf2ab4fb172f24d1f32`。应用重建至本机健康分别为 7.146 秒和 7.156 秒，数据库持续运行，两站公网健康、首页资源和鉴权检查均通过。切换前云悠采样到 2 条在途请求，随后 1 条完成、1 条取消；泉哥采样到 0 条。[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/46251063402)

两站分别在登录后的用量统计（密钥分组）和消耗排行榜（渠道）依次打开本周、本月、全部，再切回已打开的周期。以下为本次浏览器从点击到表格显示的单次观测，包含自动化操作开销。“超过 15 秒”表示首次检查时仍在加载，后续已确认显示数据。

| 站点与页面 | 首次打开本周 | 首次打开本月 | 首次打开全部 | 从全部切回本周 |
| --- | ---: | ---: | ---: | ---: |
| 云悠 · 用量统计 | 3.40 秒 | 1.02 秒 | 2.86 秒 | 0.31 秒 |
| 云悠 · 消耗排行榜 | 9.92 秒 | 8.84 秒 | 3.00 秒 | 0.29 秒 |
| 泉哥 · 用量统计 | 0.94 秒 | 超过 15 秒 | 0.79 秒 | 0.33 秒 |
| 泉哥 · 消耗排行榜 | 超过 15 秒 | 超过 15 秒 | 1.60 秒 | 0.28 秒 |

## rc1-fork.29 请求页加载、页码和渠道标签排序（2026-11-28）

请求列表减少重复的会话历史查询。页码模式独立读取总数，统计失败时仍可翻相邻页。PostgreSQL 16 已覆盖请求 ID 相差 127、128、129 的边界，本机浏览器验证了翻页、筛选及新增请求后的刷新。[请求日志维护记录](zh/development/request-log-diagnostics.md)

本版同时纳入渠道标签拖动排序、Astra 指令模板和两个 GPT-5.6 型号的退役提示。相对 fork.28 无数据库迁移、历史回填或新增配置。[正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.29)已部署到云悠和泉哥，均通过登录态请求页刷新与翻页验收。[切换与计时记录](zh/development/request-log-diagnostics.md#双站上线与请求页实测)

## rc1-fork.28 请求计费显示和用量对账（2026-11-26）

从 fork.27 升级无需数据库迁移或历史账单回填。成本统计缓存更新后，核对按日汇总与长范围分页的计费成本、渠道成本是否一致。旧请求快照只能展示已保留的金额，缺少分项依据时基础合计显示「—」。

后台请求列表和详情展示请求执行时的最终计费，具备系统渠道读取权限的管理员可在悬浮详情核对渠道成本和倍率。项目用量统计的四个维度及模型明细可选看渠道成本。渠道消耗榜、用量统计分别记住本机的列显示选择，首次默认隐藏。同步上游时核对历史账单、归档倍率、零价与权限边界。[统计口径](zh/development/consumption-statistics.md)

[fork.28 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.28) 于新加坡时间 11 月 26 日 00:27 发布，对应源码 `c31f32d4f6ba7ec19b36a121338008c05428d5ae`。同一提交的 [Test](https://github.com/Syh1906/axon-hub/actions/runs/45649547741)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/45649547687)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/45649547794)、[Govulncheck](https://github.com/Syh1906/axon-hub/actions/runs/45649547705) 均通过。[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/45650424564) 完成 Linux amd64、arm64 镜像和临时 PostgreSQL 启动验证。GitHub 创建发布草稿时曾返回 HTTP 500，恢复后沿用同一标签和镜像完成发布。两站均使用发布清单中的固定摘要 `sha256:939d71d63c77fff13aa18cc54294645c26c9eb9c50212d749f4694e9763cf73e`。

| 站点 | 恢复健康（11 月 26 日，新加坡时间） | 应用重建至健康 | 切换前在途请求的结果 | 恢复健康后新建的请求 |
| --- | --- | --- | --- | --- |
| 云悠 | 00:29:26 | 6.867 秒 | 0 笔 | 截至 00:31:57，9 笔完成、2 笔处理中 |
| 泉哥 | 00:31:13 | 33.255 秒 | 3 笔取消、2 笔失败 | 截至 00:31:59，16 笔完成、2 笔处理中 |

两站的本机和公网健康接口均返回 fork.28 和目标源码提交，各站 34 个首页静态资源、初始化状态、匿名鉴权及跨域预检通过。PostgreSQL 容器和启动时间保持一致，应用意外重启次数为 0。每站各抽查一笔升级前账单的 Token 数、渠道成本、计费成本及记录的倍率，均与切换前一致。云悠另核对了一笔分组计费与渠道倍率不同的历史账单。生产验收未登录管理员页面逐项操作。

本次无需数据库迁移。两站均已清理本轮临时配置副本，保留 fork.27 的应用镜像以便回切，未创建数据库备份。

## rc1-fork.27 密钥与分组全局倍率、费用对照和消耗排行（2026-11-25）

打开分组渠道倍率时汇总本组已启用密钥的全部已加载配置，包括匹配的停用渠道。密钥和分组可分别设置全局倍率，升级后已有记录默认继承。核对请求计费、同价路由与备份恢复的倍率顺序。[计费测试](../internal/server/biz/key_channel_rates_test.go)

用量概览与费用对照默认查今天，趋势固定展示报表时区本月 1 日至今天的每日用量。费用对照一次取出本组账单供三层汇总共用，按编号读取请求日期，保留归档及仅恢复账单的归属。

同步上游时核对项目限制、成员状态与渠道去重。模型指定的渠道被排除时，同一次汇总按需读取一次渠道清单，各配置仍分别匹配。成员可用渠道读取失败时，已保存的倍率仍可编辑和保存。[渠道范围测试](../internal/server/biz/key_rate_channel_scope_test.go) · [管理说明](zh/guides/self-usage.md#渠道倍率与费用对照)

渠道消耗榜按逐笔最终计费金额排名，渠道成本列默认隐藏，可手动打开对账。核对跨渠道重试、归档、日期切片及长范围分页的父行和模型行。渠道管理的今日成本继续采用供应侧金额。[统计口径](zh/development/consumption-statistics.md)

从 `v1.0.0-rc1-fork.26` 升级时，`api_keys` 和 `api_key_groups` 各新增一个可空的 `global_rate` 字段。已有记录保持空值，继续继承原倍率。普通快照的构建预检会拒绝这次表结构变更。回退到 fork.26 前须核对业务是否已使用全局倍率，并关闭旧版自动迁移以保留新增字段。旧版计费不会使用这两个字段。[升级测试](../internal/server/db/key_group_upgrade_test.go) · [快照与部署约束](zh/development/release.md#按需快照镜像)

[fork.27 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.27) 对应源码 `4fe671d7bce6b2bbe080961134e6baeaa4f4dced`。首次云端测试中，一项 HTTP 上传采样断言失败。该用例本地连续运行 20 次通过，同一提交重跑失败的后端任务后通过。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/45633144543) · [双架构构建与 PostgreSQL 启动验证](https://github.com/Syh1906/axon-hub/actions/runs/45636180862)

云悠和泉哥均从 fork.26 更新至发布清单中的镜像摘要 `sha256:58114ad7a75b258decec65f5f6264067f7402a92a04fa1f62889ccf3f66ab14d`。下表时间为 11 月 25 日新加坡时间。

| 站点 | 恢复健康 | 应用重建至健康 | 切换前采到的在途请求 | 恢复健康后新建的请求 |
| --- | --- | --- | --- | --- |
| 云悠 | 22:47:04 | 7.147 秒 | 0 笔 | 截至 22:48:57，12 笔完成、1 笔处理中 |
| 泉哥 | 22:48:15 | 7.356 秒 | 9 笔中 5 笔取消、4 笔失败 | 截至 22:48:56，17 笔完成、1 笔取消、6 笔处理中 |

两站的本机和公网健康接口均返回正式版本及源码提交。各站验证了初始化状态、34 个首页静态资源和匿名接口鉴权。PostgreSQL 容器及启动时间保持一致，两个新增倍率字段均可为空，验收时尚无已设置的全局倍率。每站各抽查一笔旧用量，Token 数和金额与升级前一致。本次未在生产环境以管理员身份修改倍率或测量费用对照加载耗时。

两站均已清理本轮临时配置副本，保留 fork.26 镜像。未创建数据库备份。

## rc1-fork.26 连接复用、渠道倍率展示与模型目录（2026-11-24）

从 fork.25 升级无需数据库迁移。本版同时包含密钥可用渠道范围与同名渠道展示、旧版 Codex 模型目录兼容及 Sol 输入能力修正。

HTTP 入站转 WS 时，分别判断上游连接是否可用、上一轮历史是否能作为本轮前缀。同步上游时核对握手能力声明、历史改写后的全量发送、旧响应编号的连接归属、写后禁止重放，以及分段日志的 WS 消息大小。双网关回归覆盖 HTTP → WS → HTTP，核对改写历史后沿用连接，追加带状态的上一轮回答后仅转发增量，并由末级网关向 HTTP 上游还原正确历史。未知能力端点另覆盖同会话并发改写和无法比较历史时的重连。[接入说明](zh/guides/codex-integration.md) · [双网关回归](../internal/server/api/responses_two_gateways_test.go)

[fork.26 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.26) 对应源码 `4d95921cf6b8dbf7621b4346edb16cecc4c71f22`。同一提交的 [Test](https://github.com/Syh1906/axon-hub/actions/runs/45382598501)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/45382598695)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/45382598838) 和 [Govulncheck](https://github.com/Syh1906/axon-hub/actions/runs/45382598518) 均通过。[发布流程](https://github.com/Syh1906/axon-hub/actions/runs/45383761567) 完成 Linux amd64、arm64 镜像合成与临时 PostgreSQL 启动验证。两站均按发布清单中的固定摘要 `sha256:d5611f319985c3d42bb5ae447992de6ca8f6527117918a0d286b1049f4bee4f8` 部署。

| 站点 | 恢复健康（11 月 24 日，新加坡时间） | 应用重建至健康 | 切换前在途请求的结果 | 恢复后至 19:35:20 的自然 API 请求 |
| --- | --- | --- | --- | --- |
| 云悠 | 19:32:13 | 8.78 秒 | 0 笔 | 11 完成、1 失败 |
| 泉哥 | 19:33:59 | 9.01 秒 | 6 笔中 1 完成、4 失败、1 取消 | 39 完成、1 失败、1 取消、5 处理中 |

云悠观察期内的 1 笔失败经过魔影渠道，发生在泉哥切换窗口。双站就绪后另核实云悠经魔影完成了 4 笔 WS 执行。上述请求计数不用于估算连接复用率或首字改善，效果评估需要更长的同口径样本。

两站均通过本机和公网健康、版本与源码提交、初始化状态、34 个首页静态资源及模型接口鉴权检查。应用重启计数为 0，PostgreSQL 容器与启动时间保持原值。两站均已清理本轮临时配置副本，保留 fork.25 镜像用于应用回退。

## rc1-fork.25 统计交互、渠道倍率与 Responses 传输（2026-11-24）

本次从 fork.24 升级。项目用量和排行榜的可见行随附模型明细，大榜单按期间排名分页。启动时自动新增分组和密钥渠道倍率表、计费快照与相应索引。部署时核对结构、旧账保留和默认继承行为。

[fork.25 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.25)对应源码 `7685a56b2fad0d2ff7b8313e9ab2825b639f1b2c`。[Test](https://github.com/Syh1906/axon-hub/actions/runs/45343074484)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/45343074475)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/45343074371) 和 [Govulncheck](https://github.com/Syh1906/axon-hub/actions/runs/45343074434) 均通过。[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/45343867036)在 PostgreSQL 上验证启动后发布了 Linux amd64、arm64 镜像及 `release.json`。两站均使用清单中的固定镜像摘要 `sha256:5c866f3f410e9459a8886c9539670eaad16a7e6250cdf08c5501f4ea2cac4849`。

| 站点 | 恢复健康（11 月 24 日，新加坡时间） | 重建应用至健康 | 切换前采到的在途请求及最终状态 | 恢复后新建的 API 请求 |
| --- | --- | --- | --- | --- |
| 云悠 | 15:03:13 | 6.855 秒 | 0 笔 | 截至 15:07:07，16 笔完成 |
| 泉哥 | 15:06:32 | 42.433 秒 | 6 笔，其中 4 笔取消、2 笔失败 | 截至 15:07:13，10 笔完成、3 笔处理中 |

两站的 PostgreSQL 容器持续运行。每站核实了两张倍率表、11 个新增字段、7 个有效索引，倍率规则均为空。每站抽查一笔升级前用量，Token 数和费用一致。本机与公网版本、初始化状态、首页引用的 34 个静态资源、匿名接口鉴权及预检请求均通过。应用意外重启和启动致命错误均为 0。生产验收未使用管理员身份测量统计页首屏或点击展开的耗时。

本轮临时配置副本已清理，未创建数据库备份。两站保留 fork.24 镜像。回退前须核对已保存的倍率和在途请求，并禁用旧版自动迁移，以保留新增字段和索引。

### 渠道级 Responses 上游传输策略

维护渠道请求设置时，核对自动、优先 WS 和仅 WS 的保存回读、普通 HTTP 客户端的首次 WS 转发、握手失败的 HTTP 回退边界，以及后台请求与压缩接口。已有渠道默认使用自动模式。参见[渠道管理](zh/guides/channel-management.md)。

## rc1-fork.24 自助用量日志刷新正式发布与双站验收（2026-11-24）

个人密钥和管理员分组用量沿用请求页的刷新与更新方式。浏览历史时暂停定时刷新，回顶后重新读取首批。统计与日志使用相同的刷新入口，连续加载保留授权范围、筛选条件和阅读位置。本地隔离数据库的两入口真实接口联调和独立复核均已通过。

[正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.24)对应源码 `7defa373b04cff2580f2dc0864a38f798b12c795`。[Test](https://github.com/Syh1906/axon-hub/actions/runs/45222643285)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/45222643634)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/45222643473) 和 [Govulncheck](https://github.com/Syh1906/axon-hub/actions/runs/45222643493) 均通过。[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/45224002640)验证了 PostgreSQL 镜像启动并发布 Linux amd64、arm64 镜像及 `release.json`。两站从 fork.23 更新到同一固定镜像摘要 `sha256:49768a22380e9d6650a777070c2f4b8839acb633c6ac131152dcce423879f89c`。

| 站点 | 恢复健康（11 月 24 日，新加坡时间） | 重建应用并等待健康 | 切换前采到的在途请求 | 恢复后新建的 API 请求 |
| --- | --- | --- | --- | --- |
| 云悠 | 01:15:12 | 6.776 秒 | 0 笔 | 截至 01:17:10，15 笔完成，2 笔处理中 |
| 泉哥 | 01:16:54 | 7.032 秒 | 0 笔 | 截至 01:17:13，3 笔完成，3 笔处理中 |

两站本机与公网均返回正式版本及对应源码提交。公网初始化状态、各 34 个前端资源、匿名模型与自助用量接口鉴权、跨域预检均通过。应用意外重启与启动致命错误均为 0。PostgreSQL 容器一致，本版没有数据库迁移。两站临时配置副本已清理，保留 fork.23 镜像供回退。线上未使用实际密钥登录用量页。

## rc1-fork.23 统计性能优化正式发布与双站验收（2026-11-23）

[正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.23)对应源码 `237a85ed542e47a269f7d42a94f9d0f42644dc92`。同提交的 [Test](https://github.com/Syh1906/axon-hub/actions/runs/45195525463)、Lint、Build 和 Govulncheck 全部通过。[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/45196961410)使用 PostgreSQL 验证镜像启动，发布 Linux amd64、arm64 镜像及 `release.json`。两站均由 fork.22 更新至固定镜像摘要 `sha256:ed5582bb58e577f3c6daf92ceff6bf170d94228394ba9e908d78107912b5cd0c`。

| 站点 | 恢复健康（新加坡时间） | 重建应用并等待健康 | 切换前采到的在途请求 | 恢复后新建的 API 请求 |
| --- | --- | --- | --- | --- |
| 云悠 | 22:48:30 | 7.170 秒 | 0 笔 | 截至 22:50:45，9 笔完成 |
| 泉哥 | 22:50:10 | 7.173 秒 | 3 笔，其中 2 笔失败、1 笔取消 | 截至 22:50:47，8 笔完成、3 笔处理中 |

两站的本机及公网健康接口均返回正式版本和源码提交，初始化状态、各 34 项前端资源、匿名鉴权和跨域预检通过。两站均确认归档表已建立按请求编号查询的有效索引 `usage_archive_by_request_id`，无需数据回填。PostgreSQL 容器 ID 保持一致，应用意外重启 0 次。本次临时配置副本已清理，保留 fork.22 镜像供回退。此次部署验收未测量登录后台后渠道今日用量、用量统计和消耗排行榜的端到端刷新耗时。

## rc1-fork.22 精简正式发布与双站验收（2026-11-23）

- [正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.22)对应源码 `6d01957e8f9bde6cef64144652eadf1feb317583`。维护分支同提交的 [Test](https://github.com/Syh1906/axon-hub/actions/runs/45112485140)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/45112485073)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/45112485182) 和 [Govulncheck](https://github.com/Syh1906/axon-hub/actions/runs/45112485058) 均通过。[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/45113311482)验证了 PostgreSQL 启动并发布 Linux amd64、arm64 镜像和 `release.json`。两站使用同一固定摘要 `sha256:f17bb02cb7bae91de2dd82c0cdd1e3a47f897c570a20b332b55e10144b506ce6`。
- 新加坡时间泉哥 12:49:49、云悠 12:50:51 达到容器健康，重建应用并等待健康分别用时 8.013 秒和 7.101 秒。两站的本机与公网版本、源码提交、初始化状态、各 34 项同源静态资源及匿名鉴权均通过。PostgreSQL 容器 ID 和应用内存额度核对一致，应用重启计数均为 0。旧镜像仍可用于回退，本版无需数据库迁移。
- 泉哥启用站间字典接收，云悠为三个直连渠道共用的六个 HTTPS POST 路径启用发送，涵盖 Responses、上下文压缩、Chat Completions、Messages、令牌计数和 Alpha Search。两端已核对运行容器挂载的配置。55 秒自然流量观测中，云悠进入了字典编码分支并收到了可用回执，泉哥收到字典编码正文。随后独立观测 55 秒，泉哥有 4 次执行到解压正文摘要校验通过后的处理步骤。观测仅计数，不记录提示词、请求头或字典内容。
- 切换前泉哥有 2 笔、云悠有 1 笔近期在途请求。跨越切换时刻的记录中，泉哥 2 笔失败，云悠 1 笔取消。到 12:54:30，各站恢复健康后新建的请求中，云悠已完成 23 笔、泉哥已完成 71 笔，各有 2 笔处理中。云悠直连渠道已完成 13 次执行。长期内存和带宽收益尚未测量。

## 原生对话转发的内存开销与站间字典压缩（rc1-fork.22）

- 原生 Responses 透传复用未改动的请求和事件；模型映射、提示保护和协作历史修复仍需验证原始输入完整。同步上游时复核[透传实现](../internal/server/orchestrator/pass_through.go)与[大正文基准](../internal/server/orchestrator/responses_request_chain_test.go)。
- 流式文本落账按实际适配器选择增量聚合。同步时核对 Chat、旧 Completions、Responses、Messages、Gemini、Ollama、AI SDK 及订阅／中转适配器的分片转换、缓存用量、尾段计费和取消；开启原始分片存档或调试转储时保留原始流，特别核对[Claude Code 工具名前缀处理](../llm/transformer/anthropic/claudecode/outbound_test.go)和 [OpenCode 会话包装](../llm/transformer/opencode/outbound_test.go)。[入口](../internal/server/orchestrator/stream_history.go) · [交付与结算](../internal/server/orchestrator/stream_delivery_accounting_baseline_test.go)
- HTTP 大正文、未知长度／压缩正文、WS 排队和预热共用实例字节额度。原始帧与内部 JSON 只交接给需要它们的消费者。同步连接池时核对[拨号上下文](../llm/httpclient/dial_context.go)，拨号结束应释放请求正文和追踪回调。双站字典压缩按认证身份、明确的 HTTPS 端点和对端回执启用。只有对端在推理前拒绝旧字典才补发，且实际发送的正文须用于上传和计费档位判定。维护时核对[配置与隔离范围](zh/guides/storage-maintenance.md)、[双网关与正文释放](../internal/server/api/responses_body_memory_test.go)和[字典失效处理](../llm/httpclient/peer_dictionary_test.go)。

## rc1-fork.21 精简正式发布与双站验收（2026-11-22）

- [正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.21) 对应源码 `3ff8bd2bd28dd18f66af9da5249f37a01d6f1263`。[Test](https://github.com/Syh1906/axon-hub/actions/runs/45027739259)、Build、Lint、Govulncheck 均通过。[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/45028470945) 验证了 PostgreSQL 启动，发布 Linux amd64、arm64 镜像及 `release.json`。两站固定到同一镜像摘要 `sha256:def1169a34c561b75d5f9115a61687c0e8b73faa38f3f9e4ca1dc6a271204aa0`。
- 新加坡时间云悠 21:45:26、泉哥 21:47:03 达到容器健康，重建及健康等待分别为 7.681 秒和 26.361 秒。本机及公网返回正式版本和源码提交，两站初始化状态、各 34 项同源前端资源及匿名鉴权通过。PostgreSQL 容器 ID、应用资源设置和原有挂载配置保持一致，临时配置副本已清理。无数据库迁移，保留 fork.20 镜像。
- 切换前采样云悠 0 笔在途，泉哥 4 笔在途均记为取消。截至 21:47:34–36，云悠新实例启动后的 API 请求已有 45 笔完成、1 笔失败、1 笔取消、4 笔处理中；泉哥 6 笔完成、4 笔处理中，AIHub 渠道已有 6 次成功执行。两站新应用意外重启均为 0。此窗口内尚未观察到自动试用 HTTP/1.1 的日志；AIHub 的首字收益需用后续同类请求验证。

## 各渠道按真实首字选择 HTTP 协议（rc1-fork.21）

- 2026-11-22 完成本地阶段验收及独立复审。定向用例验证固定端点优先、自动回退并发上限、空文本容器计时、按出站模型分组及配置备份恢复；真实后台完成保存和刷新回读。从 fork.20 升级无数据库迁移。

- 「请求处理 → 转发行为」提供实例默认协议和自动请求压缩，保存后新请求生效，固定端点优先。明确的 HTTP/2 协议错误会使后续同端点派发暂时回退。错误回退和速度试用共享同源并发额度。维护时复核系统设置备份恢复、权限、固定端点优先级，以及空文本容器和正文覆盖模型的学习口径。

- 共用 HTTP 客户端的流式 HTTPS POST 按渠道及同类工作量比较首个模型或工具输出。两次 HTTP/1.1 试用之间插入新的 HTTP/2 对照，保留显式固定端点、连接数约束和失败退回。普通 JSON 对话端点可以各自协商请求压缩。同步上游时用[首字协议学习测试](../llm/httpclient/transport_protocol_learning_test.go)和[网关端到端测试](../internal/server/api/responses_two_gateways_test.go)核对选择、渠道隔离和不重复派发。配置和计时口径见[维护说明](zh/guides/storage-maintenance.md)。

## rc1-fork.20 正式发布与双站验收（2026-11-21）

- [正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.20)和[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/44909451015)对应源码 `76d380c7abb1d2e34dc40004b12b442ec6107233`。同提交 Test、Build、Lint 和 Govulncheck 均通过。精简发布包含 Linux amd64、arm64 镜像与 `release.json`，双站固定镜像摘要为 `sha256:d3a7dcb1c5668bdecc0315012620b9e6da170f826668897d3e682a51d959f233`。
- 新加坡时间云悠 21:41:38、泉哥 21:43:10 达到容器健康，重建及等待健康分别耗时 6.922 秒和 8.444 秒。两站均核对本机和公网版本、源码提交、初始化、34 项同源前端资源和匿名鉴权。PostgreSQL 容器、应用资源及挂载配置保持一致，临时配置副本已清理，保留 fork.19 回退镜像。
- 切换前开始、切换后更新的请求中，云悠 1 条取消、1 条失败，泉哥 1 条失败。后续采样两站分别已有 32 条、8 条请求完成，分别有 30 次、6 次加速执行记录了发送凭据。此次没有发起收费探测请求，也没有逐笔核对实际账单。

## rc1-fork.19 正式发布与双站验收（2026-11-21）

- [正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.19)与[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/44894197547)对应提交 `03a4314204c585d0409a46e10715c540eb0b2b10`。独立复核、本地真实慢传测试及同提交 Test、Build、Lint、Govulncheck 通过。双站镜像摘要 `sha256:074c7bc9435d47800d7541be7b9c7de8199d4706a8588379eda225a560c59a47`。
- 新加坡时间 18:32:43 切换云悠，18:35:04 切换泉哥。两站公网健康接口返回新版本与目标提交，容器健康、无意外重启，数据库容器 ID 保持一致，升级后均有成功业务请求。切换前采样，云悠无在途请求，泉哥 8 笔中 6 笔取消、2 笔失败，客户端是否逐笔重试无法确认。发布验收时尚未观察到生产自然流量触发新策略，实际首字收益需要后续同条件样本。

## Responses 大请求自动选择上传协议（fork.19）

同步上游时核对同一请求只走一次协议选择、同源在途上限、配置与账号隔离、上传超时退回自动协商，以及 WebSocket 和 zstd 的适用条件。[连接学习实现](../llm/httpclient/transport_protocol_learning.go) · [使用说明](zh/guides/storage-maintenance.md)

## rc1-fork.18 正式发布与双站验收（2026-11-21）

- 基于 fork.17 发布[精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.18)。提交 `b49b428d10b7e99d626cfe289cd0ba0a3818b0ac` 的 Test、Build、Lint、Govulncheck 均通过。[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/44888898964) 已检查双架构镜像，两站使用同一摘要 `sha256:28540e15ecb603179319bcdf0e7cb5eb27a5041a711bd62336136169360e2289`。
- 新加坡时间 17:27:00 开始切换云悠，31.9 秒后容器健康。17:29:25 开始切换泉哥，17:29:46 开始数据迁移，17:31:56 迁移完成，17:32:00 本机和公网均返回健康，17:32:25 Docker 健康检查通过。两站保留原数据库容器，系统版本、会话索引、预算证据、初始化、首页及各 34 项同源资源、匿名鉴权、CORS 检查通过。临时配置副本均已回收。
- 云悠切换前 2 笔在途均记为取消，泉哥 13 笔中 12 笔取消、1 笔完成。切换后两站已有成功业务请求。圆圆的 Responses 精确地址启用 HTTP/1.1 长连接和 zstd。泉哥 #244037 复用连接，将 14.01 MB 压至 10.27 MB，上传 2.23 秒、页面首字 12.27 秒、总耗时 13.14 秒。旧版回切必须保留本次新增的数据库结构，操作条件见[更新日志](../CHANGELOG.md)。

## Responses 大正文上传协议（fork.18）

- 支持按完整 HTTPS POST 地址设置 HTTP/1.1 长连接，可与现有 zstd 请求压缩组合。同步上游时复核端点匹配、同源其他路径、重定向、连接复用和失败换池。用 [HTTP 客户端回归](../llm/httpclient/transport_pool_test.go) 和 [配置说明](zh/guides/storage-maintenance.md) 核对行为。

## 渠道能力探测与逐项启停（fork.18）

- 渠道探测覆盖新增渠道草稿和已有渠道。维护时核对 Codex 搜索、Responses 工具、WebSocket 以及独立媒体接口的请求和返回依据。已验证的功能与启停选择分别保存，草稿取消不创建渠道；重测失败应保留既有选择。

## 请求会话筛选与最终思考预算（fork.18）

项目请求日志和 API Key 自助用量共用三行首列，按客户端会话 ID 精确查询。密钥页按授权范围联动请求、用量和归档统计。升级迁移 `v1.0.0-rc1-fork.18` 只从可核实的历史数据补齐会话和预算。同步上游时核对会话来源、请求索引、回合内配置更新、终态预算回报及执行归属。[使用说明](zh/guides/self-usage.md)

## AxonHub 级联的结算档位（fork.18）

- 上游账单的计费模式可以通过 Responses、WebSocket 和 Chat Completions 回传。下游选择「优先上游返回」时按该模式和本地定价结算，预算预留仍使用原有依据。复验供应商返回标准、上游按客户端收取 Fast 时下游的实际扣款，以及恢复结算仅入账一次。[计费说明](zh/guides/cost-tracking.md)
- 本地验收覆盖直连供应商与两台网关串联。两站独立定价的 HTTP 普通及流式请求、WebSocket 传输及显式续聊均有定向用例。三台网关串联并在中间把 Chat 转为 Responses 时，若末次用量包晚于已送出的完成事件，中间站的档位可能在回执之后变化，该组合不在本次验收范围。

## rc1-fork.17 发布与双机更新（2026-11-21）

- 本次从 fork.16 递增，包含 Codex 目录字段优先级、Gemini 显式缓存、单批流速统计及视频创建结果修复。数据库增量和回切影响见[更新日志](../CHANGELOG.md)。Codex 目录相关的 143 项本地定向测试通过。
- [精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.17) 对应提交 `47f719247d2fde21c4051322fb066998bbc8232d`。Test、Build、Lint、Govulncheck 和[双架构镜像发布](https://github.com/Syh1906/axon-hub/actions/runs/44799335413) 均通过。两站使用相同镜像摘要 `sha256:8e696f9c14bb4072ffc40d48727590eb8060f7611121eaeac5f98abb953048cf`。
- 新加坡时间 03:15:13 切换云悠，03:15:21 切换泉哥，从开始重建到本机健康检查分别约 2 秒、3 秒。两站公网健康接口返回 fork.17 及相同源码提交，各自的首页及 34 项静态资源、初始化状态、匿名模型 API 鉴权均通过。原数据库容器保持运行，新增表和两个可空字段已就绪。两站模型卡的 6.2 Astra 均声明文字、图片，6.2 Sol 均声明文字、图片、音频。应用容器重启次数为零，无 OOM 标记。
- 两站部署目录分别保存了固定摘要清单和本次收据 `upgrade-rc1-fork17-20261121.json`。未创建数据库备份，未用生产密钥向供应商发送推理请求。

## rc1-fork.16 正式发布与双机更新（2026-11-20）

- [精简工作流](https://github.com/Syh1906/axon-hub/actions/runs/44742784562) 从 `6cb5e4d87ef1fe1888edcf1d0f7fd77423c86d36` 发布[正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.16)。源提交 Test、Build、Lint、Govulncheck 全部通过。双架构镜像固定摘要为 `sha256:668cd140b841e7a27b183b759b55bb5cda4962a0184f2e68c98d387dda3faab8`。
- 新加坡时间 21:23:41 云悠开始切换，7.069 秒重建至健康；21:24:05 泉哥开始切换，耗时 7.268 秒。两台本机和公网的版本、提交、健康、初始化、首页及 34 项静态资源、匿名 API 鉴权和 CORS 验收通过。数据库与其他容器保持原实例，应用重启计数均为零，无 OOM 或启动致命错误标记。
- 切换前 10 分钟内创建、且切换时仍在处理或切换后有更新的请求中，云悠无记录，泉哥有 7 条最终记录为取消。未重放请求或调用真实供应商。两台均已清理本轮临时配置副本，保留 fork.15 回退镜像；本次无数据库迁移或数据库备份。

## rc1-fork.15 正式发布与双机更新（2026-11-20）

- [精简发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/44718979385) 已从提交 `d3cee468a347bfcdea78c24696eef5bd8bd4bdc1` 发布 [fork.15 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.15)。该提交的 Test、Build、Lint、Govulncheck 全部通过。清单同时覆盖 Linux amd64 和 arm64，固定镜像为 `ghcr.io/syh1906/axon-hub@sha256:faa5522097f0ee5fc8de8c9c92cb51af2c9c8bd6867ee6c1c97970da1254f789`。
- 新加坡时间 18:32:22 云悠开始切换，重建至健康 7.098 秒；18:32:41 泉哥开始切换，重建至健康 36.995 秒。两台内外版本、提交、健康、初始化、34 项同源静态资源、匿名模型接口 401 均通过。应用重启计数为零，无 OOM，沿用原数据库容器，可空字段 requests.stream_timing 已建立；两台活动目录均为官方源码。
- 切换开始前 10 秒至本机验收结束的请求创建记录中，云悠无记录；泉哥采样时为完成 4、取消 6、处理中 1。没有重放请求或执行付费推理。此次未新建数据库备份，保留 fork.14 固定镜像；切回旧镜像不会删除新增字段。

基于本仓库 fork.14，纳入 Codex 基础目录订阅、兼容修复和仓库默认目录，以及请求流式计时、Responses 续传和 Alpha Search 修复。结束帧缺少输出时复用经过流事件校验的完整输出项；HTTP 请求在 WebSocket 执行器实际发送时封装。精简发布提供双架构镜像和清单。变更与 schema 说明见 [更新日志](../CHANGELOG.md)。

> Parent: [AGENTS.md](../AGENTS.md)

## 请求首字、平均流速与上游续聊（待发布）

- 请求流速保留原始估算值，单批输出在数值下方标记。渠道统计按执行排除已确认的单批返回；模型分析展示测速和单批数量。无用量时独立回读分批；OpenRouter、Copilot 推理及通过 Chat 入口返回的 Responses 事件按实际内容计数。
- 请求列表与个人用量列表使用最终转发的语义首字和vLLM 平均流速（输出 token 减一，再除以首个有效输出到结束的秒数）。请求上的可空 `stream_timing` 记录成功写出的首段、正文和尾段，支持旧记录与备份还原。渠道评分与归档报表继续使用原有样本和公式。[计时契约](zh/guides/storage-maintenance.md#请求列表的首字与平均流速)
- 对 HTTP 入站按已验证模型、出口和凭据选择上游 WS，并在原连接上核对响应编号和连接代次。需要完整历史的提示、保护、插件与条件选路沿用完整输入。无状态出口核对最终正文后共享旧历史，预算从临时占用原子转交给新快照。主备继承请求剩余时限，已知备用上传来不及时终止本次派发。[HTTP 续聊回归](../internal/server/api/responses_protocol_continuation_test.go) · [三轮历史回归](../internal/server/orchestrator/responses_snapshot_test.go)
- 复核短续聊的三个边界。带额度的调用按完整历史预估，同一密钥改为只允许其他渠道时重走现有选路；上游省略终帧内容时核对已交付的工具项与正文。切换备用地址前被剩余时限阻止时保留上一次真实错误。所有用量列表的悬浮使用同一执行的 token、转发时长与正文批次。[额度回归](../internal/server/orchestrator/budget_test.go) · [正文交付回归](../internal/contexts/responses_event_timing_test.go)

## Responses 空闲连接与历史压缩（2026-11-20，待发布）

- 上游 WS 连接在空闲期间回复心跳并发现关闭。同步上游时核对单一读取者、跨执行器的连接代次、写入前恢复完整历史和重新核对预算、写入后禁止重放，以及关停时空闲连接的回收。[连接读取](../llm/transformer/openai/responses/websocket_pool_reader.go)
- 普通 Responses HTTP 渠道的 Codex 压缩首事件超时支持实例内 30 秒重复派发冷却，默认只观察。严格按当前操作身份和最终请求匹配，过期后只放行一次试探，本地拒绝时归还试探资格。同步时核对 HTTP/WS 同一正文、透传、权限来源和实际供应商调用次数。[配置及诊断](zh/guides/storage-maintenance.md#codex-历史压缩的重复请求)

## rc1-fork.14 正式发布与双机更新（2026-11-19）

- 发布范围为 fork.13 之后的维护分支改动，包括首内容、逐跳压缩、新会话选路以及 Responses 渠道档位与计费。新加坡时间 22:08:33，[精简工作流](https://github.com/Syh1906/axon-hub/actions/runs/44539412358)以提交 `8d703fd5abb2f6ede68a2ed377a7ba26dc3f7111` 发布 [fork.14 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.14)，已设为最新版本。该提交的 [Test](https://github.com/Syh1906/axon-hub/actions/runs/44538018861)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/44538019032)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/44538019080) 和 [Govulncheck](https://github.com/Syh1906/axon-hub/actions/runs/44538019152) 均通过。
- 两机使用同一双架构镜像 `ghcr.io/syh1906/axon-hub@sha256:89cfe984dd708370519bc93eb6c2c0dc091f79d2df32486ab363c257b2414ccd`。唯一发布附件 `release.json` 的 SHA-256 为 `18e98fa36ad588eaba5a4a612328d1b45ccd9d82fc5b368be41493e3d899a1d4`，与两台落盘清单相同。
- 云悠 22:13:12 开始切换，22:13:19 验收完成，重建至健康 6.527 秒。泉哥 22:14:08 创建新容器，6.054 秒后首次健康，22:20:23 完成复核。两站内外健康、版本和源码提交、初始化状态、匿名模型接口鉴权、各 35 项同源页面资源检查通过；应用重启计数均为 0。只更新应用，数据库容器身份保持，无新增数据库迁移，未做数据库备份。
- 泉哥首次容器配置比对未通过。逐项核对实际挂载来源、目标、读写开关及 8 GiB／2 CPU／256 进程限制，与原 Compose 配置一致；复核期间应用在线，未再次重建。两站已清理临时配置副本，保留旧镜像及本版部署收据 `upgrade-rc1-fork14-20261119.json`。未实测逐请求中断时间或生产费用。
- 本地已验证默认标准、同档优先、跨协议降档、实际发送档位回退、固定档预算和结算，以及旧渠道和旧价格页兼容。真实上游账单与生产首内容收益未在本地验证。[渠道使用说明](zh/guides/channel-management.md)

### 通用首内容与逐跳请求编码

- 首内容比较以实际写出的非空增量或完整条目为准，保留准备、准入后派发和上传时钟。新会话的出口试验默认只观察；显式分流时复用已有优先级、来源、价格和健康检查，同时支持同渠道内的等优先级 HTTP 地址。上游同步时核对候选截取、重试顺序、严格来源及实付用量。[选路条件](zh/guides/load-balance.md#新会话首内容对照)
- Responses HTTP 仅学习同一资源和认证范围内对请求 zstd 的明确声明。双网关各自宣告自身能力，可关闭学习、宣告或对单个 URL 禁用。慢上传与编码成本参与后续选择，遇到 415 冷却；沿用重定向和重放边界。[请求编码与图片处理](zh/guides/storage-maintenance.md#图片请求的数字摘要)
- 相同不可变正文复用图片位置和内容摘要，读取服务档位时流式跳过大字段，保留重复键、无效值及覆写计费语义。本轮无 schema 或 data migration。
- 维护回归覆盖默认 0% 的同分重试顺序、已写终态时立即续聊的地址归属、缺失用量与明确零缓存、满并发渠道和不同推理映射。PNG 与整包编码共用两个工作槽，自动编码以同尺寸原文的真实上传为基线。灰度收益须按自然请求另外核验。

## rc1-fork.13 正式发布与双机更新（2026-11-19）

- 新加坡时间 13:20:28 发布 [rc1-fork.13 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.13)。[精简发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/44463854414) 以 `bba4f47b9678be8a28426e67aa74f8e7b410a8f1` 构建 Linux amd64、arm64 镜像，镜像启动和版本检查通过。同提交 Test、Build、Lint、Govulncheck 均通过。
- 两站均核对固定镜像 `ghcr.io/syh1906/axon-hub@sha256:abc9ef6acbd1c91377cb95b20e562f0fd93763cdf18da8ab811e2528a01eef60`。唯一发布附件 `release.json` 的 SHA-256 为 `232b47dd27b2aa64287659e8168e9fa0184071f38f97e2252861f17d142bab01`，两机落盘的清单与 GitHub 资产一致。
- 云悠于 13:22:36、泉哥于 13:23:01 完成 fork.12 → fork.13 验收，应用重建至健康分别为 6.748 秒和 9.107 秒。内外版本与源码提交、初始化状态、各站 34 项同源前端资源、匿名模型接口鉴权及数据库容器身份均已核对。仅替换应用，保留原配置和 fork.12 镜像，无新迁移，未做数据库备份。
- 切换前后，泉哥一笔原有流在交付阶段失败，云悠一笔请求于泉哥验收后出现 EOF。此后两站各自已有同渠道成功执行；这些记录不能独立确定两笔失败的因果关系。可选图片和传输压缩未另行启用。公网首字 P95、分钟级等待比例及实际费用变化留待同类自然流量验证。

### 流式首内容与大请求传输

- Responses 原生 HTTP 可对已验证的完整端点无损压缩请求正文。图片可按本机渠道只复用已有压缩结果。配置默认关闭。合入上游时核对完整历史恢复、真实 HTTP 路径、重定向、写入后重放约束、缓存项目隔离与费用依据。[配置与观测](zh/guides/storage-maintenance.md#图片请求的数字摘要)
- 请求分段和传输日志使用 `axon_request_id` 表示本站数据库编号，区分请求跟踪字段 `request_id`。Responses 新增首次上游事件、首个非空文本／推理／工具等增量及同类增量首次成功写出的时间、类型和事件字节数。只返回完成事件的响应没有增量时间，仍可有有效模型内容。
- 渠道间的慢首字差异通过[自然流量对照](../scripts/maintenance/compare-first-content.sql)离线核实。查询按网关选定的端点组合、模型及档位比较同类单次成功执行，保留尝试结局分母。线上沿用已发布的评分和会话归属。新会话灰度前应核实价格及并发条件。[对照口径](zh/guides/load-balance.md#延迟感知策略-latencyaware)

### Responses 上游 WS 自动试连

- 手动验证模型 WS 时，`response.create.input` 使用用户消息列表，文本放在 `content` 的 `input_text` 项中，并显式发送 `store: false` 以兼容要求关闭响应存储的上游。
- 2026-11-19 用待发布版本在隔离环境中验证了两个渠道的 `gpt-6.2-sol`。此前要求列表输入和关闭存储的渠道通过 WS 返回有效输出并正常完成，全程 2.793 秒；另一渠道在 582 毫秒后返回握手 HTTP 400，模型请求尚未发出。
- 已启用双协议的渠道，首个匹配的客户端 WS 回合在缺少有效记录时尝试原生 WS；同一配置、端点、凭据和模型的并发回合可直接走 HTTP。冷却结束后下一笔业务可再次尝试，成功需取得模型正常完成和有效输出。
- 核对握手 HTTP 400 和发送后关闭 1013 的区别。手动验证保留上游结果，双协议业务遇到无具体错误信息的握手 400 可安全转用已配置的 HTTP 端点。已发送模型请求后保持原重放边界。

## rc1-fork.12 正式发布与双机更新（2026-11-19）

- [正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.12) 于新加坡时间 09:41:59 发布。[精简发版](https://github.com/Syh1906/axon-hub/actions/runs/44438186552) 以 `ac01e6a4f1d0ad2bca47e34af1b849b0b835b06b` 构建 Linux amd64、arm64 镜像。该提交的 Test、Build、Lint、Govulncheck 全部通过。
- 镜像固定为 `ghcr.io/syh1906/axon-hub@sha256:d638f1476390bd25b4b314313d11d7bd334f26cbe6863a90457c0d9b0e4f6633`，两台生产机的 `release.json` SHA-256 均为 `e0b0c04f365be2e21b64a26b206d769386f4fba73ab75bd16e6e7fb5883dfbe3`。
- 云悠于 09:44:35、泉哥于 09:44:56 完成 fork.11 → fork.12 验收。两次成功切换的应用重建至健康分别用时 6.536 秒和 6.754 秒。两机均通过内外版本和提交号、初始化状态、34 项同源前端资源及匿名模型接口鉴权检查。两台数据库容器均沿用原实例，本次未做数据库备份。
- 云悠首次切换时，验收脚本误把外部 CDN 脚本计入同源资源并触发回退。修正验收范围后用同一发布镜像完成切换。至 09:46:09，泉哥新实例启动后有 9 次请求执行已完成、2 次处理中，云悠同期暂无新执行记录。尚无同条件生产样本用于比较此次更新前后的首字耗时。

沿用 rc1 基线，正式精简发布。包含渠道档位路由与覆写计费、模型兜底计价、耗时展示、通用模型目录以及本次 Responses 网关优化。无新增数据库迁移或必填配置。

### Responses 渠道验证与请求链耗时

- 渠道协议设置和批量健康检查支持指定模型的原生 WS 验证。真实与测试的证据按渠道配置、端点、凭据和实际模型区分，使用现有执行记录的 selection JSON 和本机有期限的缓存。同步时检查仅 WS 的约束、不同 HTTP 路径、请求发出后的重放边界和跨连接恢复。[Codex 集成指南](zh/guides/codex-integration.md)
- 核对 Responses 完整历史、受保护或经插件修改的正文与客户端可见输出。同协议透传保留模型映射、请求头和独立可写正文。带图、工具调用、加密项和推理配置继续按原协议处理。检查预算准入的真实预留、零费用和未知费用。
- 以请求号核对同回合失败、各次上游上传与响应头、有效内容、网关写出及预算结算。生成的 GraphQL 仅扩展渠道管理接口，执行证据沿用既有 JSON 字段，本项无需数据库迁移。

### 通用模型卡与公开目录

- OpenAI 扩展列表与详情沿用可见模型卡，包含明确声明的推理支持、可用档位与输入类型。借鉴 ChouUn `fceb30dc`；同步上游时复核普通列表默认开关、Key 别名和渠道协议限制。
- Anthropic 列表与详情按权限返回原生格式，支持双向分页。总上下文、最大输入与最大输出分别保存。复核逐实际型号的协议覆盖、请求协议条件和原生服务端工具的渠道限制。Codex 完整定义继续独立。
- 模型卡 JSON 增加可选字段，旧卡按未知处理，无需数据库迁移。复核三个导入入口、显式关闭推理和右侧整卡替换。[模型管理](zh/guides/model-management.md) · [Anthropic 模型接口](zh/api-reference/anthropic-api.md)

## rc1-fork.11 正式发布与双机更新（2026-11-18）

- 发布范围：相对 fork.10 纳入维护分支的渠道规则匹配、Codex 公开目录、原生计数／文本补全／音频／重排修正，以及分组临时加额（`05f5e070`）。精简正式发布设置为 `prerelease=false`、`publishBinaries=false`，无新增 schema 或数据迁移。
- 分组加额已完成独立审查、定向测试及本地真实页面跨截止点回读。生产不通过实际发放额度来验收；发布和双机部署状态分别据实记录。
- [正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.11) 为 latest，[精简发版 44257997959](https://github.com/Syh1906/axon-hub/actions/runs/44257997959) 成功。源码 `0c87d028cceaa9d88fdf5e1a25dceb898544b9e2`；同提交 Test、Build、Lint、Govulncheck 全部通过。唯一附件 `release.json` 的 SHA-256 为 `6c962c9429e451e0af13e031db871dcf55fa5f732e80a3ea34f076050a5d2481`。
- 两机从实际运行的 fork.9 依次更新到同一固定镜像 `ghcr.io/syh1906/axon-hub@sha256:33a9491eef0f0d068b1dce6b9dde3550628c73092b6e53db7e9aa927c96dc3af`。云悠／泉哥于新加坡时间 15:31:50／15:34:17 通过基础验收，应用重建及等待健康分别为 6.615／6.803 秒，不是逐请求停机实测。两机内外版本、提交、初始化、首页静态资源和匿名鉴权通过，数据库容器身份未变，未创建数据库备份。远端清单及收据已回读，临时配置副本已清除；保留旧 fork.9 镜像。没有在生产发放额度或主动调用收费模型。

目录优先级复验点：官方源码、官方发布快照、URL、上传或粘贴 JSON，以及官方缺少型号时选中的渠道资料，都优先应用模型页逐字段配置。同步上游时核对外层模型卡和专用上下文优先于手写 Codex 覆写，再核对多渠道人工限制是否一致、Key 与请求协议筛选，以及正则下各型号的来源。详见[选择基础目录来源](zh/guides/codex-integration.md#选择基础目录来源)。

公开目录复验点：实际渠道别名的最大上下文可收紧最终值；预览、固定定义发布和自动目录均尊重可见路线的工具协议；最近一次检查与上次成功下载分别保存，无变化、失败和后续恢复须正确回读。

Codex 公开目录同步：同步上游时检查匿名获取、周期与手动触发、失败保留、模型页逐字段继承、思考档位及管理权限。复验 URL 订阅及本机导入时，用旧客户端获取新版采集目录中的模型，并核对条目明确声明的最低客户端版本仍生效。入口与快照回退见 [Codex 集成指南](zh/guides/codex-integration.md#官方发布快照兜底与回退)。复用 systems 表，无数据库迁移。

本台账按 feature 和 bugfix topic 记录本 fork 相对上游 AxonHub 的差异，供新增 fork 改动和
同步上游时核对。这里只记录已确认的行为、代码归属和证据；是否保留、调整或删除
fork 改动，由用户决定。

## 长期保留：原生计数、文本补全、音频流和重排计量

[Issue #6](https://github.com/Syh1906/axon-hub/issues/6) 的维护决定：四项能力均纳入 `release/v1.0.x`，后续发版和同步上游时逐项复核。首次发布为 `v1.0.0-rc1-fork.10`；下表包含此后在维护线上补齐的行为，不代表原镜像已更新。无新增数据库迁移。

| 能力 | 发版和上游同步时要保持的行为 | 定向回归 |
| --- | --- | --- |
| [Anthropic 输入计数](zh/api-reference/anthropic-api.md#token-计数) | 只调用可用的原生计数出口；跳过 Bedrock Messages。权限、并发、模型映射、脱敏与非流式约束继续生效；即使开启透传和空回复检测，零也是有效结果，不记生成消费。 | `TestTokenCountAuthenticatedPipeline`、`TestTokenCountProtectedRoute`、`TestTokenCountBudgetClosesAtZero` |
| [旧版文本补全](zh/api-reference/openai-api.md#旧版文本-completions-api) | 批量输入不拆分，按索引保留答案。仅支持流式的渠道也能向普通客户端返回顶层 `choices`；开启或关闭透传时，非法计量不丢答案，未知与明确零不混记。 | `TestCompletionNativeHTTPContract`、`TestCompletionAggregateRetainsChoiceIndexes` |
| [音频流](zh/api-reference/openai-api.md#流式语音合成) | 二进制音频首片后断流必须体现为读取失败；不完整或类型冲突的 SSE 结束事件不能透传为成功，渠道执行和客户端请求的状态与实际结果一致。 | `TestWriteBinaryStream_TruncatedAfterFirstChunk`、`TestAudioSSERequiresCompleteEvent`、`TestAudioTerminalHTTPContract` |
| [Jina 重排](zh/api-reference/rerank-api.md#响应格式) | 只有总数时计为输入；明确的输入零保留，缺失或负数不当作有效 Token 记录，不影响排序结果。 | `TestRerankUsageInputAccounting`、`TestRerankNegativeUsageDoesNotEnterLedger` |

## 旧版 Completions 原生输入与用量（2026-11-18，rc1-fork.10）

同批协议修复涵盖两项独立的客户端行为：

- 二进制语音已传出首片时，供应商读错会中断 HTTP 传输，避免客户端接受截断文件；首片前仍返回结构化错误。归属：`internal/server/api/chat.go` 与 HTTP recovery。带真实 HTTP 读取的截断回归和隔离上游验证通过。
- Jina 重排的上游若只报告总 Token，转换后的输入用量取该数；显式输入零与缺失的计数保持区分。归属：`llm/transformer/jina/`。已验证上游报告 5 个 Token 时转换后仍为 5；不需要数据库迁移。

- 修复原生 `prompt` 数组无法进入转换器的问题，统一结构保留 JSON 原形并在一次供应商请求中转发；支持文本、文本数组、Token ID 与 Token ID 数组列表，不新增拆请求引擎。
- 修复关闭原样透传时，缺失或不完整用量被序列化为 0 Token 的问题。显式零与未知用量分别处理，普通响应、SSE 和聚合保持一致；聚合保留多条 choice 的索引、文本和停止原因。
- 归属：`llm/completion.go` 与 `llm/transformer/openai/completion*`。无数据库迁移。契约见[中文 OpenAI 参考](zh/api-reference/openai-api.md#旧版文本-completions-api)和[英文参考](en/api-reference/openai-api.md#legacy-text-completions-api)。
- 协议修复提交 `ea99341d`。原生往返、缺量/零量、数组、多 choice 与 HTTP 请求回归使用隔离上游。发布说明与生产实例更新分别维护。


## 原生 Anthropic Token 计数（2026-11-18，rc1-fork.10）

- 新增 `/v1/messages/count_tokens` 和 `/anthropic/v1/messages/count_tokens`。复用调用方身份、模型与渠道选择、并发和请求记录；仅使用原生 Anthropic 计数，不回退为生成请求。
- 计数结果与生成用量分开，不写消费日志或费用结算；保留原生文本、图片、工具和 beta 参数。模型别名仍生效，计数不注入项目生成提示词。
- 出站插件按 `anthropic/count_tokens` 保护已选模型和非流式语义。回归同时检查每个已注册协议都有明确策略，以及计数请求不能被插件改换模型或启用流式。
- 代码归属：`llm/transformer/anthropic/token_count.go`、LLM 请求类型/能力表、`internal/server/api/anthropic.go`、路由与 orchestrator 的候选和计费分支；Vertex 执行器保留计数请求类型。无数据库迁移。
- 接口契约见[中文参考](zh/api-reference/anthropic-api.md#token-计数)与[英文参考](en/api-reference/anthropic-api.md#token-counting)。Bedrock 暂不支持；真实供应商与 OAuth/Vertex 凭据验收不属于本次合成测试结论。
- 定向验证通过：原生文本/图片/工具负载、模型映射、非法计数、Vertex 地址转换、两条 HTTP 入口的有效/无效 Key 与模型权限、协议白名单、计数无消费日志、成功/错误时预算零费用收尾；既有生成预算扣费回归通过。使用 Go 测试和合成上游，无真实模型调用。
- 验证命令（仓库根目录）：`go test -p=1 ./internal/server/orchestrator ./internal/server -run 'TestTokenCount|TestChannelProtocol|TestBudgetPipelineRejectsBeforeTransportAndSettlesActualCost'`；LLM 模块：`go -C llm test -p=1 ./transformer/anthropic ./vertex -run TestTokenCount`。测试进程使用 `GOMAXPROCS=2`，未执行 lint、构建或部署命令。
- 协议实现提交 `7a1d2307`。上游新增计数入口时核对原生字段保真、协议白名单、缺失计数报错、计数不收费及预算占用释放。


## 浏览器语言默认与翻译刷新修复（2026-11-17，已随 rc1-fork.9 发布并更新双机）

- 修复请求列表耗时单元格在翻译器替换文字节点后，由空耗时更新到首字／总耗时触发的 `insertBefore` 异常。每项动态文字分别作为完整字符串更新，不覆盖浏览器 DOM 方法、不全站禁用翻译。通用错误页提供中英文说明和重新加载，不再一律显示 500。
- 语言模式统一为 `auto / zh / en`；按浏览器语言列表匹配，全部不支持时英文。管理页面在网络或缓存账号资料的语言就绪后再渲染，避免导航捕获旧语言；页面 `lang` 同步。手选账号偏好保存并回读，未登录与自助用量页只记浏览器选择，旧 `i18nextLng` 缓存退出优先级。
- 新账号默认 `auto`；一次性 data migration `v1.0.0-rc1-fork.9` 将所有老账号转为 `auto`，保留权限和更新时间，事务提交完成标记。重复运行不清掉后续手选值；共享账号缓存键升级到 `user:v2:`，防止迁移前缓存覆盖新值。Ent 默认值和生成代码同步，无新增表、列或权限要求。
- 已对照原始上游 rc1（`d2935453`）的两项 schema migration 与 beta9 及之前 data migration；新迁移位于 fork.8 之后、rc2 之前，不修改已发布迁移。SQLite／PostgreSQL 16／MySQL 8.4 升级、重入，以及 SQLite 回滚通过；真实内置浏览器完成翻译结构对照、只读账号保存回读、重新登录、自动模式恢复与自助页隔离。
- 代码归属：`language-preference.ts`（new）、`languageStore.ts`（new）、`useLanguage.ts`、认证与资料入口、请求耗时单元格及 `datamigrate/v1.0.0-rc1-fork.9.go`（new）。实现提交 `08b16e40` 已推送。普通快照不支持迁移，本次改发精简正式版，仅镜像与清单。详细命令、测试与限制见[实施记录](../.agent/summary/browser-language-fix-20261117.md)。
- 独立 `gpt-6.1-sol / max` 审查与主执行者自检完成；补修新鲜账号缓存返回、续期期间在途旧资料覆盖保存结果，以及账号管理自助页的语言来源冲突。`account-profile.ts`（new）统一两处保存后的缓存同步；27 项有效前端测试、受影响类型检查和缓存返回浏览器补验通过。最终未发现剩余阻断项；生产使用者原始现场及全部翻译插件尚未复验。
- 当前正式版及双机运行版本为 [v1.0.0-rc1-fork.9](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.9)，发布源码 `e5d3f1e84e70761a12bd4515d274fae3e345e8ce`。[精简发布 44063632868](https://github.com/Syh1906/axon-hub/actions/runs/44063632868)及同提交 Test `44061822614`、Build `44061822609`、Lint `44061823324`、Govulncheck `44061822695` 全部成功；正式/latest，仅 Linux amd64／arm64 镜像和 `release.json`。
- 固定镜像 `ghcr.io/syh1906/axon-hub@sha256:11c0617c5c932d80da385097b550a854f53d158c28e8ee671f4e1da1d18cbde1`；清单 SHA-256 `7c575292e6ffa54e52918296663ded75b70151d310358511b51d3d86dbcee729`。云悠／泉哥分别在新加坡时间 18:28:16／18:32:43 完成基础验收，重建及健康等待 6.818／7.172 秒，不是逐请求停机实测。
- 两机共 5 个老账号迁移为 `auto`，语言列默认值及迁移完成标记正确，权限／删除状态／更新时间摘要保持。仍为 520 列／131 索引，除语言默认值外结构摘要不变；内外健康、版本／完整提交、初始化、34 项页面资源、匿名鉴权和 CORS 通过，其他容器、应用资源及非镜像配置保持。
- 泉哥切换窗口内，云悠 1 条已开始输出的转发请求因流缺少终态失败，并有 500／502 重试；该渠道随后已有 16 次成功执行。不是零中断更新。18:39 最终复查两机 healthy、重启数 0；不把基础验收视为生产原始翻译报错已现场复验。
- 未创建数据库备份或重建数据卷；两机本轮各 10 个临时文件及配置副本已清理，旧 fork.8 镜像保留。旧镜像不理解 `auto`，仅换回镜像不能恢复迁移前语言偏好。收据、命令和限制见[本轮发布部署记录（本地）](../.agent/summary/release-rc1-fork9-20261117.md)。

上一正式版（2026-11-17）：`v1.0.0-rc1-fork.8`，源码 `100e0c3b75bfabeef92793eea1507bccf233c6a9`，当时已完成双机基础验收。统计小时汇总与续算优化上线，无数据库结构变化；生产登录后页面延迟未验。当次泉哥切换窗口出现跨机重试，另有上游加密内容错误，以下保留其历史记录。

此前正式版为 `v1.0.0-rc1-fork.5`，源码 `6f135434`；大请求分段超时、图片保真优化、精简发版与双机基础部署验收完成。自然流量已出现新的分段计时及图片优化记录；泉哥切换窗口影响了一条经云悠转发的请求，不宣称零中断或全部上游超时已消除。

## rc1-fork.8 统计加载性能（2026-11-17，已发布并更新双机）

- 性能实现与复审提交 `16539b357d266240619448e55d9aee3d359e2a25`；发布源码 `100e0c3b75bfabeef92793eea1507bccf233c6a9`。比较基线 fork.7，原始上游保持 rc1。[正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.8)／[精简发布 44018089295](https://github.com/Syh1906/axon-hub/actions/runs/44018089295)成功，正式/latest，仅双架构镜像与 release.json；同提交 Test `44016864958`、Build `44016865071`、Lint `44016864994`、Govulncheck `44016865260` 全部成功。
- 固定镜像 `ghcr.io/syh1906/axon-hub@sha256:bb4ca7a1dcc2bcc7e3b0c8888368ff65e7d5a3da694fab49a347ef35a11ac9fd`；清单 SHA-256 `8d7ab1a3d9eee606bdd0bd7e41ff5e34dc7ad371825eff36945bfcfe7172c283` 与 GitHub 附件一致。
- 云悠／泉哥分别在新加坡时间 12:44:31／12:50:42 完成基础验收，应用重建及健康等待 6.577／7.345 秒。内外健康、完整版本／提交、初始化、34 项资源、匿名鉴权及 CORS 通过；520 列／131 索引、关键编号摘要、环境／资源／挂载／代理及其他容器保持。泉哥验收修正挂载列表顺序比较后重验，没有重复重建。
- 泉哥切换窗口使云悠 3 条转发请求出现 500／502 重试告警，窗口后同渠道已有 15 条成功执行；随后另有同一跨机请求因上游 `invalid_encrypted_content` 失败，尚未定因。未观察到新统计错误，泉哥 failed 日任务 70 是升级前旧记录。内置浏览器停在登录页，未读取凭据；不宣称登录后统计延迟、长期性能或全部请求无异常。
- 不备份数据库、不改数据卷；两机各 12 项本轮临时文件及配置副本已清理，旧 fork.7 镜像暂留（标称 62,370,082 字节），未清理历史镜像或 prune。详细证据见[本轮发布部署记录（本地）](../.agent/summary/release-rc1-fork8-20261117.md)。

- 泉哥 fork.7 的本月渠道统计失败已通过请求编号和日期任务确认；单日 21,888 请求场景暴露按执行编号反复扫过历史、读取汇总前批量回写执行、多个日期共用超时预算等开销。具体计划、数值对照和限制见[调查与验证记录](../.agent/summary/statistics-root-performance-20261117.md)。
- 日期汇总改为复用小时事实，仅重算来源修订变化的小时；已完成小时独立提交，最终在同一读取快照内复核。PostgreSQL 从范围内请求定位执行／账目；日期统计直接求样本总量，不先逐条回写执行。已有渠道控件的投影批次改为日期顺序续读及集合写入。
- 日任务预算独立，调度轮次预算不再提前取消下一天；预算耗尽保留已完成小时续算，真实错误继续失败。保持权限、计价分母、跨渠道费用、归档、当前成员关系及 GraphQL 返回契约。
- 主要归属：`consumption_hourly.go`（new）、`consumption_postgres.go`（new）、统计查询／执行准备／worker；复用已有汇总表，不新增 schema、索引或迁移，不作废未变化旧日结果。中英文统计开发说明同步。
- SQLite／隔离 PostgreSQL 16／MySQL 8.4 定向验证；16 万历史＋目标日 2 万请求的单次本地首次约 0.61 秒，月范围补齐剩余历史约 5.84 秒。不是生产 HTTP 延迟；已部署，生产持续并发与登录后页面体验仍未验证。
- 已完成指定 `gpt-6.1-sol / max` 独立审查与主代理自检；修复预算取消分类和结果发布时未释放租约两个相关边界，真实错误保持失败。新增假时间 worker 回归与真实 GraphQL／调度器月周日六场景通过，最终无剩余代码审查阻塞；详情见同一调查记录。

## rc1-fork.7 协议策略、统计与请求控制（2026-11-17，已发布并更新双机）

- [正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.7)／[精简发布 43927183251](https://github.com/Syh1906/axon-hub/actions/runs/43927183251) 成功，正式/latest，仅 amd64／arm64 镜像及 release.json。比较基线 fork.6，包含统计刷新／并发一致性、图片预算、Responses 档位及协议阶段全部改动；原始上游仍为 looplj/axonhub rc1。
- 源码 `6a2788f5ca84c8c9b15035dd169221808e71190f` 的 Test `43924966789`、Build `43924966906`、Lint `43924966957`、Govulncheck `43924967025` 全部通过。第一次云端检查发现导航／查询拆分／测试依赖／预算期望未同步，定向修正测试后以同一 fork.7 编号继续，未覆盖已发布版本。
- 固定镜像 `ghcr.io/syh1906/axon-hub@sha256:35d54e127929e12a64a1e8a0ad6fd809053ef0ffdc7581c352f906b3e521e70b`；清单 SHA-256 `404ba3f57e2666daca80e2614dcb0bd1231031244302bd838b50a07faaa7d86a`，与 GitHub 附件和双机原始清单一致。双架构构建与临时 PostgreSQL 启动检查通过。
- 统计改动新增 statistics_revisions、执行表 6 个与用量表 3 个 statistics 字段及索引，Ent 自动升级；无新增 data migration。部署在线准备、只重建应用，不备份数据库、不改数据卷／代理／资源配置。回退旧版会失去新协议限制和档位控制，需核对配置需求。
- 云悠／泉哥分别于新加坡时间 02:28:57／02:34:34 完成基础验收；应用重建及健康等待 6.690／10.264 秒，不等于逐请求停机实测。两机内外健康、完整版本／提交、初始化、34 项页面资源、匿名 401、metrics 404、CORS 204 均通过；数据库列数 507→520、索引 125→131，旧结构和配置对象编号保持，其他容器、环境／资源／挂载及代理配置未变，应用重启数 0。
- 短时自然流量：云悠 46 完成、3 失败、1 处理中；泉哥 42 完成、4 取消、12 处理中。云悠失败 #33159／#33163／#33165 均指向泉哥，结束在重建窗口：一条缺失流终态、两条 502；窗口后同渠道已有 11 条成功，未再观察到失败。泉哥警告为客户端断开，两机匿名 401 为预期验收请求。未主动收费推理或宣称长期无故障。
- 远端临时目录各 19 文件（含配置副本）经归属、摘要、普通文件及进程退出检查后已清理；release.json、deployment.json 和永久收据已更新。旧正式 fork.6 镜像每台标称 62,137,786 字节，暂留待用户决定；未删除历史镜像、未 prune，标称大小不等于可释放空间。完整过程见[发布部署记录（本地）](../.agent/summary/release-rc1-fork7-20261117.md)。
- 协议阶段独立 gpt-6.1-sol / max 审查与自检有界通过。更新说明见[本次更新说明](../.github/release-notes.md)；真实供应商全部能力、生产规模性能、登录后全部页面和回退演练未验证。

## rc1-fork.6 自动连接扩缩容与快照退役（2026-11-15）

- [正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.6)／[精简发布 43639889595](https://github.com/Syh1906/axon-hub/actions/runs/43639889595)成功，正式/latest，仅 Linux amd64／arm64 镜像及 `release.json`；源码 `269412f52dd18ac31ef113f9018752c251316329`。同提交维护分支 push 的 Test `43639140900`、Build `43639142368`、Lint `43639140876`、Govulncheck `43639140927` 均通过；发布复用该 Test，并通过临时 PostgreSQL 启动检查。
- 固定镜像 `ghcr.io/syh1906/axon-hub@sha256:842e987861b85f96d0a2fba5b58efc90cfab8a8568eca213fbc0d492bdb2df4d`；清单 SHA-256 `1112990771cd2dd9e344bbb9c2895d056dc427ed472d5fbdf89477c35dce8efb`，与 GitHub 附件及双机原始字节一致。相对 fork.5 无 schema/data migration、Go 依赖或必填配置变化。
- 独立 gpt-6.1-sol / max 审查、自检与本地阶段验收完成。首次云端测试发现响应 EOF 早于上传完成回调时丢失有效扩容证据，修复后确定顺序回归、全部自适应用例重复20次及完整 httpclient／pipeline 通过；最终提交云端全部通过后才创建新 tag，没有覆盖已发布产物。
- 新加坡时间云悠 05:01:46、泉哥 05:05:19 开始应用切换，重建及健康等待 6.797／7.511 秒；基础验收分别于 05:03:13、05:05:29 完成。云悠验收脚本曾误要求简版 version 输出包含提交号，按实际格式修正后只重新验证，完整提交始终由内外 health 核实，没有重复重建。耗时不是逐请求停机实测。
- 双机内外健康、版本／完整提交、初始化、34项首页资源、匿名401及CORS204通过；数据库结构与渠道／模型／项目／Key编号集合、环境／资源／挂载、代理和非镜像配置、其他容器身份／启动时间保持，应用重启数均0。未备份数据库、未重建数据卷。
- 云悠约477秒观察为37完成、1取消、1处理中；泉哥约264秒为52完成、3取消、3处理中，无失败请求。错误日志仅为验收发出的预期匿名401，告警为客户端取消，最终复查未发现未分类异常。自然流量观察到试增两组、收益不足停止扩容并回收；没有观察到足以证明长期吞吐收益的同条件对照。
- 旧快照 `snapshot-641410e9916d-43605316825-1` 的双机本地镜像已在全部容器引用核对后删除；[预演 43641169933](https://github.com/Syh1906/axon-hub/actions/runs/43641169933)及[退役 43641274709](https://github.com/Syh1906/axon-hub/actions/runs/43641274709)成功，精确删除三个 GHCR 包版本和三个旧构建附件，旧工作流附件回读为空。保留 fork.5 正式回退镜像及历史清单／收据，无 prune。
- 临时配置副本和一次性部署工具已按归属／路径／文件集合核对清理，当前 release.json／deployment.json及双机私有记录已更新。未主动收费探测、长期压测、完整供应商验证或回退演练；本地未执行race。详细证据见[本轮部署记录（本地）](../.agent/summary/release-rc1-fork6-20261115.md)。

## rc1-fork.5 大请求优化与双机更新（2026-11-14）

- [正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.5)／[精简发版 43461960796](https://github.com/Syh1906/axon-hub/actions/runs/43461960796)成功，正式/latest，`prerelease=false`、`publishBinaries=false`，仅 Linux amd64／arm64 镜像及 `release.json`。源码 `6f135434c728f631c909efe73f3dc42c47cd36d1`；同提交 Test `43460397929`、Build `43460397951`、Lint `43460397974`、Govulncheck `43460398164` 全部通过，发布复用该 Test。
- 固定镜像 `ghcr.io/syh1906/axon-hub@sha256:d0f5ff06c458f28b652004b40a490d9499375a959bdd1d6de4901dd6c7872d34`；部署清单 SHA-256 `9c9539e3c6fd1c14c07305b59165564df9d899b139b82acfe27649b4de4acb87`。相对 fork.4 没有 schema/data migration 或第三方依赖变化。
- 新加坡时间云悠 00:32:37、泉哥 00:34:05 完成基础验收；重建加健康等待分别 6.477／11.002 秒，不是逐请求停机实测。切换由可查询阶段、PID和结束收据的一次性任务完成，未再发生同步工具超时中断。
- 双机内外健康、版本/完整提交、初始化、34 项首页资源、匿名 GraphQL 401、CORS 204 均通过。数据库结构及渠道/模型/项目/Key编号集合、环境、资源、挂载、Compose 非镜像配置和其他容器身份保持；应用重启数均为 0。
- 云悠早期自然采样 5 完成、1 失败；失败请求 #24002 指向泉哥，发生在其切换窗口，三次上游尝试均返回 502。随后 #24003 重试后完成，窗口后该路径连续 5 条执行完成。泉哥采样 32 完成、6 处理中、1 取消；两条约 6.7 MB 请求实际触发 5 张 PNG 优化及缓存复用，节省体积约 17.7／31.5 KB；上传分别约 26.18／25.84 秒，上传后首事件等待约 19.43／9.46 秒。普通图片收益明显小于纯色合成样本，不能外推长期成功率或消除全部 524。
- 两台发布清单、部署指针及私有收据已更新；临时配置副本、脚本和任务日志已校验清理，没有数据库备份、数据卷重建或旧镜像清理。fork.4 镜像保留用于回退。没有新增收费调用、长时间压测或实际回退演练；详细证据见本地 [发布与双机收据](../.agent/summary/release-rc1-fork5-20261114.md)。

## rc1-fork.4 统计加载优化与双机更新（2026-11-13）

- [正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.4)／[精简发版43387476619](https://github.com/Syh1906/axon-hub/actions/runs/43387476619)成功，正式/latest，`prerelease=false`、`publishBinaries=false`，仅双架构镜像及 `release.json`。源码 `a982f2ef4e314227019d5a593460545d638bb718`；同提交 Test `43386548782`、Build `43386548667`、Lint `43386548826`、Govulncheck `43386548511` 全部通过，包含 PostgreSQL 升级路径检查。
- 固定镜像 `ghcr.io/syh1906/axon-hub@sha256:e7e0961c583ab4a6e9b909e3ae82ff77ac0163889ada2ad2c8701352304f7460`；清单 SHA-256 `67ef573286d49aa4cd1f4a7a75eb4083bebf7d0de739eaafc7d13392d70f8821`。
- 本次包括统计字段精简、PostgreSQL 用量关联、日期汇总后台回填、历史修正及浏览器周期复用。独立 `gpt-6.1-sol / max` 审查、主代理自检及本地定向验收已通过，详见[复审验收记录](../.agent/summary/consumption-review-20261113.md)。
- 数据库仅新增可重建 `consumption_snapshots` 及索引，既有表与 data migration 不变；同提交云端测试增加 PostgreSQL 升级路径检查。回退只切应用不能视为数据库恢复，不自动删表；按现行维护规则不备份数据库。
- 云悠于新加坡时间 15:49:46 完成基础验收，重建及健康等待 6.644 秒。泉哥原 SSH 切换调用在 30 秒超时后留下已停止旧容器及未启动新容器；确认无残留切换进程后继续同一 Compose 操作，16:01:34 完成基础验收。旧容器停止至新容器启动相隔 362.211 秒，首次观察健康为 15:59:53；这不是逐请求中断时长实测。
- 双机内外健康、版本/源码、初始化、34 项首页资源及匿名 401 通过；新增统计表 17 列、5 个索引，旧表结构及渠道/模型/项目/Key编号集合一致。数据库、其他容器、环境、资源及挂载保持；泉哥挂载数组顺序变化经排列比对确认内容相同，8 GiB 应用／2 GiB 数据库额度保留。
- 真实登录页面：云悠月度排行榜及本周／昨天切换通过；泉哥月度排行榜、昨天缓存榜、项目月度用量及本周／昨天切换通过，控制台无相关错误。首次项目月度回填等待较长，曾采样到一个失败日期，后续恢复并完整显示；未测精确冷读时延，不把本地合成 4.27 秒／6 毫秒结果当作生产承诺。
- 两台发布清单及部署收据更新，临时配置副本和部署脚本清理；旧正式镜像保留，无数据库备份或数据卷重建。未主动收费调用、全维度历史预热、长期压测或多副本验证。详细过程及限制见[发布与双机收据](../.agent/summary/release-rc1-fork4-20261113.md)。

## rc1-fork.3 协议兼容修复与双机更新（2026-11-11）

- 本地实现、定向测试及独立 `gpt-6.1-sol / max` 审查完成，阶段内无剩余 P1/P2 阻塞项。包含 DeepSeek 原生 Responses 思考记录、Claude 原生控制／工具／历史、Gemini 块顺序／签名、路由和最终出口能力约束，以及 Claude Code 直接调用方修复。
- 相对 rc1-fork.2 无 schema/data migration、第三方模块依赖和默认透传设置变化；新内部字段可缺省，不改变数据库及渠道配置。版本 `v1.0.0-rc1-fork.3`，保持 `prerelease=false`、`publishBinaries=false`，只发布双架构镜像和清单。
- 发布前云端 Govulncheck 检出 [GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859)，官方修复版本为 Go 1.26.11／1.27.4。构建镜像、根模块及两个辅助工具、安全检查同步 1.27.4，独立 llm 模块最低版本同步 1.26.11；保留原发布编号，未公开前不因 CI 修复跳号。
- [正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.3)／[精简发版43018382058](https://github.com/Syh1906/axon-hub/actions/runs/43018382058)成功，正式/latest、amd64/arm64 镜像及唯一附件 release.json。源码 `e95a6223e26b7bd803d14d6dbce80bbe1befd56f`，同提交 Test `43017360788`、Build `43017361127`、Lint `43017360731`、Govulncheck `43017360941` 全部通过。
- 镜像摘要 `sha256:9ce4e1dfe36ecf98226e7b577d9c8623c1460e9589051506e7b0377006b7fa72`；发布清单 SHA-256 `ff37ccb4638bbb4635342cde8e736691518bd2c591484b25922e4f4c176a683f`。
- 云悠／泉哥于新加坡时间20:25:42／20:28:24完成基础验收，重建及健康等待6.437／6.708秒，不等于逐请求中断实测。内外健康、版本/提交/Go1.27.4、初始化、首页34项资源及匿名401通过；数据库结构及关键编号集合、环境/资源/挂载和其他容器保持，泉哥应用8GiB／数据库2GiB额度保持。
- 仅替换应用镜像，无数据库备份、数据库或数据卷重建；临时配置副本和工具已清理，旧正式镜像保留，远端清单及部署收据更新。短时自然流量云悠6完成/1失败/1处理中，泉哥8完成/2处理中；云悠失败#18194为上游未发终态即断开，未定根因，不认定与升级无关。没有主动收费调用或完整业务／长期负载验收。详细记录见本地[发布与双机收据](../.agent/summary/release-rc1-fork3-20261111.md)。
- 根因、范围及检查证据见下方对应 bugfix topic、[更新说明](../.github/release-notes.md)和本地[独立复审记录](../.agent/summary/protocol-fidelity-review-20261111.md)。真实供应商调用、完整供应商能力矩阵和长期负载不在已完成验收范围内。

## rc1-fork.2 后台读取优化与双机更新（2026-11-11）

- [正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.2)／[精简发版 42989955513](https://github.com/Syh1906/axon-hub/actions/runs/42989955513)成功；正式/latest，amd64/arm64 镜像及唯一附件 release.json。源码 `1c0a65a093f9c356f0005e8b59e13f2c16ffd0ff`，同提交 Test／Build／Lint／Govulncheck 通过。
- 镜像摘要 `sha256:201ff56eb572b667d786825a3f240f05b2ccd730c4b1dc95e002c16e58cf217f`；清单 SHA-256 `d1fb3fa182e875827747adeb0367b13716a5c2c9dc44846c64e8ad6fd8cf6f36`。
- 本版包含下方管理读取优化及独立审查修复，另纳入 `2b70ec1e` 的 fork 正式版本快照退役校验修复；相对 fork.1 无 schema/data migration、后端运行代码或依赖变化。本地97项相关用例、改动源码定向类型检查及真实页面验收通过，独立审查无剩余代码阻塞。行为及限制见[更新说明](../.github/release-notes.md)。
- 云悠／泉哥于新加坡时间16:58:14／16:59:51完成基础验收，重建和健康等待6.393／6.960秒，不等于逐请求中断。内外健康、版本/提交、初始化、首页34项资源、匿名401通过；结构摘要、渠道/模型/项目/Key编号集合保持，系统版本更新为fork.2。
- 仅替换应用镜像，数据库和其他容器、环境、资源、挂载、代理和其他配置保持；泉哥应用8GiB／数据库2GiB新额度保留。未创建数据库备份，本轮临时配置和工具已清理，旧正式镜像保留，远端release.json／deployment.json及私有收据已更新。
- 短时自然流量云悠6完成、1处理中；泉哥4完成、1取消、6处理中，未见失败和正文超时日志。未做生产压测、登录后全页面复测、收费供应商或WS端到端验收；不能用该样本认定网络问题根治。

## v1.0.0-rc1 整合与首次正式发布（rc1-fork.1）

- 后续快照退役（2026-11-10）：用户明确授权后，两台已无引用的 Page 快照 `snapshot-f75f10494a40-42771143170-1` / `02d852de72ee…` 本地镜像已定向删除。[退役工作流 42836652913](https://github.com/Syh1906/axon-hub/actions/runs/42836652913) 删除其 GHCR 主/amd64/arm64 三个包版本及三个构建附件，回读无残留；更早三批成功快照已有 retired 收据。正式镜像、容器、卷和工作流历史保留，双机持续健康，无重建。历史“保留快照”决定仅对应发布阶段，现由本条替代。
- 退役工具局部修正 `2b70ec1e`：正式替代版本校验支持当前 `-fork.N`，保留已发布 `.syh.N` 读取；七项回归通过，包括非法编号、共享摘要及无关产物保护。计划模式成功后执行原手动流程，未扩大令牌权限。完整清单与收据见本地 `.agent/summary/snapshot-retire-20261110.md`。

- [正式 Release](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.1) / [精简发版 42832075745](https://github.com/Syh1906/axon-hub/actions/runs/42832075745) 成功；正式/latest，amd64/arm64 镜像及唯一附件 release.json。源码 `d9e0879915a8dc270c6b9e85acaf9116b7972727`，清单 SHA-256 `d1f3815ae54bd9e328736c5992f66eb6d8671e74acaac0f9ef48853f612d1aa4`，镜像摘要 `sha256:42069c614157976a43d12f6a226bfc93cf38513da317784df70d367757b60456`。
- 云悠/泉哥于新加坡时间 22:25:21 / 22:27:54 通过基础部署验收，重建及健康等待 7.291 / 7.455 秒。内外健康、版本/提交、初始化、33 项首页资源、匿名 401、新插件表与追踪字段/索引、回填完成及关键编号集合保持通过；数据库和其他容器未重建，配置仅更换镜像。本轮配置副本已删除，未创建数据库备份，旧快照和旧正式镜像全部保留、不退役。
- 自然流量样本分别为云悠 44 完成/2取消/1失败/2处理中，泉哥 8完成/1失败/2处理中。两机失败属于同一跨机请求链：泉哥上游尝试返回 `unsupported_encrypted_agent_message`，后续最终 400；云悠先 500/502 后 400。未读取请求正文、未调整渠道；该兼容失败未解决，未认定与升级无关。未复测登录后全量页面、WS真实供应商端到端、收费账单或长期负载。不能用基础健康代替完整业务验收。
- [本轮完整记录](../.agent/summary/release-rc1-fork1-20261110.md)为本地资料；双机私有证据记录在运维仓库 `release-rc1-fork1-20261110.json`。旧应用迁移可能删除未知结构，镜像保留不等于可无损回退数据库。

- 发布检查收尾：PR #5 已以 `746f3d20` 合入维护分支；首次 Lint 的 10 项格式、测试错误比较与 pprof context 问题由 `d9e08799` 局部修正。最终 Test 42830942831／Build 42830942664／Lint 42830942665／Govulncheck 42830942669 全部成功。pprof 保持仅回环地址及显式启用，未修改生产诊断配置。
- 发布比较起点为 `v1.0.0-beta12-fork.5` / `6aec4906`；其后的 Page 兼容 `48d0aaa7`、快照编号修复 `f75f1049` 及 WS 同流续接均纳入本版正式说明。合并起点为本 fork `d672328cc1b552e4ca2b24486b169614aab5d69d`，原始上游 `v1.0.0-rc1` / `d2935453d23cb1886350a3d1b15f777038af3230`。继承 ChouUn 来源保持独立记录。
- 当前状态：隔离分支 `codex/sync-original-rc1` 已完成原始 rc1 合并提交 `b309f9ec`；WS 同流续接及三项独立审查修复已验收，并已合入维护分支、发布及完成双机基础部署验收。.github/release-notes.md 覆盖上次正式版至本版的完整范围。详细实施与验证记录位于 `.agent/summary/rc1-fork1-implementation-20261110.md`（本地，不随 Git 分发）。
- 已确认取舍：管理／项目／插件导航保留二开入口；公共目录按需加载并保留手动刷新及最近成功结果；无 Retry-After 的 429 不加固定冷却；402／520 默认更快切渠道但显式重试优先；插件纳入 JSON 备份，恢复停用且清授权；历史追踪回填最后请求时间，缺明细显示未知。
- 性能：系统页签按需加载；渠道模型候选使用可取消共享查询，30 秒新鲜期，随渠道修改失效。列表每批 20 条和虚拟行渲染保持；插件菜单只读轻量 UI 目录。客户端取消公共目录等待不终止其他调用者共享的有界拉取。
- 核对范围：上游 schema／data migration 与现有 fork topics。生成文件来自整合后的 schema；无已发布迁移修改。新增 `v1.0.0-rc1-fork.1` 按 256 个追踪分批回填，版本位于 beta12-fork.5 之后、rc2 之前；SQLite／PostgreSQL 16／MySQL 8.4 均通过。
- 请求链保留计价、预算、同名渠道 ID 关联、版本优先、健康门控和会话归属、标题采用结果、Page 兼容、Codex HTTP／WS 与未知执行禁止重放。上游串行 recorder 替代 raw_stream_queue；预读仍限制 4096 事件／64 MiB，客户端取消后的已缓冲终态及停机中止尾部均有回归。
- 独立复审修正：标题请求遇到插件运行池繁忙时，与普通请求一致停止新尝试；备用分支繁忙不打断已发出的正常主响应。`title_hedge.go` 与三场景回归覆盖该边界。指定 `rc1-fork.1` 的市场安装、含插件包与 KV 的 PostgreSQL 完整迁移、真实 fork.5 schema 连续两次升级的数据保留均已补验；流程偏差和未验环境见本地 `.agent/summary/rc1-self-review-20261110.md`。
- 插件 JSON 备份属于 1.8，与系统配置开关一致；导出逐包、KV 分批，恢复重新映射 installation ID，已有插件不覆盖。新插件默认禁用并清空授权，旧格式继续兼容。核对 `internal/server/backup/plugins.go` 与 `plugins_test.go`。
- 下次同步重点：上游对无 header 冷却、目录失败缓存、流式收尾、插件 session 与标题并发、备份映射、追踪迁移的修改，不能覆盖上述差异。自己的发布工作流、正式级别和快照编号保持。


## beta12-fork.2 发布后修复与生产补验

- 2026-11-08正式发布，tag固定到`5fb338409cad152a7cab9c9787ada01f9efad6d8`；Test42388930077、Build42388930071、Lint42388930056、Govulncheck42388930074及发布42389470947均成功。双架构镜像摘要`32dad4f360bcdef0db34bcdaabed098b40b17d66d023ace34c11d7c2924d242e`，release.json附件摘要`d305f7c50288a646f081eb63398dd015cb922c2e95f94d420e2502249d438339`。
- 云悠00:15:35、泉哥00:20:25（Asia/Singapore）完成部署基础验收，随后真实浏览器复验请求渠道过程／错误详情、完整执行详情、长追踪及迁移页；原始两个页面故障不再出现。其他后台主要列表、统计维度和系统页签的只读检查已记录；未把它们当成全部写操作或收费供应商能力验收。
- 只重建Axon应用，数据库与其他容器不变。按明确授权新增两台`/app/data/migration`专用可写挂载，其他只读保护、288MiB正文tmpfs和资源配置保留；未创建数据库备份或导入数据。存储策略更新时间仍为11月3日，请求正文／分片短时缓存开启，响应正文／实时预览关闭，清理期限与磁盘阈值未改变。
- 00:31:56采样，新容器启动后云悠37完成／2取消，泉哥27完成／2取消／1处理中，无最终失败；这不是长期稳定性保证。云悠#9525在泉哥重建窗口收到三次502后切备用渠道成功，只有一条用量；状态与错误详情分别展示最终结果与历史尝试。两机互为上下游时后续更新应考虑这种短时重试和备用计费影响。
- 上轮部署验收漏掉登录后诊断及长追踪路径，本轮已补本地失败复现、直接流程回归和独立复审；仍未验证实际供应商账单、全部真实协议调用、长期负载。既有上游HTTP2/524错误与客户端取消单独记录，不归为已证实合并回归。相关源码与长期行为见下方两个topic；临时证据和清理清单保存在本地`.agent/summary/beta12-production-validation-20261107.md`。

## beta12-fork.4 正式发布与双机更新（2026-11-09）

- [正式版本](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta12-fork.4) 固定 `149bbe146563ea2bf373ee3f669ff835001955e8`；Test42587708688、Build42587708757、Lint42587708696、Govulncheck42587708710及[发布42588574729](https://github.com/Syh1906/axon-hub/actions/runs/42588574729)成功。双架构镜像 `ghcr.io/syh1906/axon-hub@sha256:86b2b26b946ec2599492d83fb9a76b39d94821d10ef94873b3ef02ac2ea7ced5`；唯一附件release.json的SHA-256为`0de7ddcb6ed1e6b954b76666e0be7e76604f464372ce6dd006516ade4cce861f`。不移动tag或替换产物。
- 统一发布后台接收／执行／写入分段期限、诊断与入口提示，以及渠道刷新／执行统计、流式收尾、历史偏好过期与标题延迟并发。旧速度与SQL结构断言在CI暴露，按既定契约局部修正并经独立复核、定向测试和最终CI通过；没有为通过测试回退运行行为。
- 两台从fork.3更新，仅切镜像并重建应用；云悠6.606秒、泉哥36.895秒为重建加健康等待，不是逐请求停机实测。新增两个channel_probes采样计数字段、系统版本正确；归档kind为varchar且无数据库枚举限制，支持execution。无新data migration，无新必填配置；Nginx、资源、挂载、存储／UA设置和配置对象编号摘要保持，数据库及其他容器未重建。
- 云悠17:00:52、泉哥17:11:48（Asia/Singapore）完成部署记录与本轮配置副本清理，分别15552／15578字节，旧镜像及历史副本保留。不创建数据库备份；旧版可能删未知列且不识别新归档类型，不保证直接切回旧镜像无损。
- 云悠账号、仪表板、渠道／动态控件、请求、渠道统计读取正常，关键GraphQL无业务错误、控制台无error/warn。泉哥账号和渠道首次超时，分别点击重试后同类页面正常；ProvidersCatalog有一次超时并沿用原内置目录。服务器实际捕获正文0字节的REQUEST_BODY_TIMEOUT／INCOMPLETE，另有CheckForUpdate外部查询超时。首次浏览器失败未完整记录，不能把服务器某条超时仅按时间／长度直接认定为同一请求；生产网络故障仍未根除。
- 速度基础公式与CCH相同，但采集终点、样本集合和异常过滤并非完全一致。泉哥#63964的185Token、8646ms总耗时、4734ms首字节，旧21.40与新47.29tok/s均可由原始值计算；首内容8541ms不是速度分母扣除项。见[完整口径边界](zh/development/consumption-statistics.md#与-cch-的对齐边界)。
- 本地交付记录：`.agent/summary/release-beta12-fork4-20261109.md`；两台完整非凭据收据保存在私有运维资料。未发送收费推理；长期并发、MySQL／外部Redis、真实账单及网络故障具体节点未验证。

## 维护检查表

### 新增或实质修改 Fork Topic

- [ ] 新增或更新一个独立 topic，不把无关改动混在同一条目中。
- [ ] 按功能来源分类：fork 自有功能的行为、实现和验证统一维护在原 Feature Topic 中，不按修复批次另立 topic 或修订小节；Bugfix Topics 记录对上游已有功能的修正，不按提交的 `feat:` / `fix:` 前缀分类。
- [ ] 记录用户可观察行为、边界、相关提交和主要代码路径。
- [ ] Bugfix 若为上游回补，记录上游来源、fork 中对应的提交及 fork 适配。
- [ ] 明确 schema migration、data migration、测试和 fixture 的影响；没有也要注明。
- [ ] 删除已经失效的描述，保证台账反映当前实现。
- [ ] 已与上游完全一致且无兼容负担的条目只保留在上游同步记录；已发布迁移等仍须维护的差异继续保留归属条目。

### 同步上游 Release

- [ ] 逐项阅读当前 topic，并对照上游在相关代码路径和行为上的变化。
- [ ] 同时核对 schema migration、data migration 及其版本顺序。
- [ ] 报告语义重叠、兼容性变化和迁移冲突，不只依赖 Git 冲突判断。
- [ ] 涉及保留、调整或删除 fork 改动时，先取得用户决定。
- [ ] 按最终实现更新 topic 中的事实、路径和相关提交。

## v1.0.0-beta12（原始上游合并，目标 beta12-fork.1）

- 状态：原始上游合并及复审修复已完成，`v1.0.0-beta12-fork.1` 已正式发布并设为最新版本，云悠、泉哥均已部署验收；发布源码固定 `aed80ce3`，后续文档回填不移动 tag。
- 来源：原始上游 `looplj/axonhub` 的 `v1.0.0-beta12`（`2b1a0f9321a4f783a4cceb2b4eb3a8303074487e`）。继承来源单独记录为 `ChouUn/axon-hub` 的 `v1.0.0-beta10-fork.7`（`b205ae8eb0db9fed6078e3a5c624bda61b36de31`）；beta10 原始基线为 `939b2bc07cc05bdf7750d7ec872290d67784d13d`。
- 合并原则：当前 fork 的计价快照、预算、模型准入、权限范围、渠道优先级、健康门控、请求正文留存和多来源 Codex 目录为权威行为；上游新增协议、供应商、认证、队列、归档统计、管理字段和安全边界在不改变上述行为的前提下接入。
- 合并提交：`50bc66fa8c9e6f750fe7736b453c0783cfe1903d`，第一父节点为本地基线 `b742b9a1`，第二父节点为原始 beta12 `2b1a0f93`；本地 `release/v1.0.x` 沿此历史维护。
- 本地调研附件（不随 Git 分发）：完整提交／文件／冲突清单见 `.agent/summary/beta12-change-inventory-20261107.jsonl`；实施过程见 `.agent/summary/beta12-fork1-progress-20261107.md`。下次同步先以本节逐项核对，再按上游路径和测试入口处理。

| 主题 | beta12 变化 | 本 fork 的最终取舍与下次核对点 |
| --- | --- | --- |
| Codex 目录与 PAT 入口 | OAuth／第三方目录、目录缓存和兼容入口 | 复用当前多来源聚合、Key／项目权限、官方快照和别名；单渠道设置只保留为可选诊断来源。核对 `codex_catalog*.go`、`codex_compatibility.go` 和 `/codex/models` 路由唯一性。 |
| Responses／流式 | HTTP／WebSocket 终态、交付确认、来源与续聊恢复 | 保留供应商终态、客户端交付、用量证据分离；HTTP 保留完整历史恢复，原生 WS 保留同一连接和上游 ID；未知执行禁止重放。同步时核对 [Sub2API 中断结算](zh/guides/cost-tracking.md#流式响应) 的首字节前取消、预算释放及重复入账。核对 `responses_session.go`、`responses_attempt.go`、`inbound.go`、`outbound.go`。 |
| 计价／预算 | 新供应商和异步任务结算 | 当前执行快照、阶梯／分时／图片分项、Key 倍率和预算锁优先；异步任务只在有供应商终态证据时结算或释放。核对 `usage_cost*`、`budget_*`、`video.go`。 |
| 渠道端点／超时 | Responses 双协议、渠道重试和嵌套超时配置 | 平铺超时字段保持公开契约：nil 继承、0 关闭；已发布的 `supportsWebSockets=true` 保留 HTTP＋WS 能力，false 关闭 WS。Codex 的两个编辑入口统一保存独立端点，保留目录 URL／JSON；旧 `transport` 和 WS URL 按原语义读取。核对 `channel_endpoint*.go`、`channel_llm.go`、GraphQL 输入回读。 |
| 透传／队列 | 上游原始事件队列和交付边界 | 保留当前 4096 事件／64 MiB 预读边界及对应溢出回归，后续队列释放需保持预算、取消和顺序。核对 `pass_through.go` 的串行 recorder（rc1 起替代 `raw_stream_queue.go`）。 |
| 权限／请求可见性 | Playground／项目读取范围调整 | 当前项目读取者查看项目全部请求的契约继续有效；仅保留跨项目隔离及服务账号授权上限。核对 scopes、请求列表 GraphQL 和测试。 |
| API Key／模型／路由 | 分组唯一性、优先级、配额和健康门控增强 | 保留项目＋分组唯一性、预算锁、模型优先级前后端上限 10、权重分层、health gate、多地址和会话来源。核对 `api_key_names.go`、`candidates*.go`、`health_gate*.go`。 |
| 统计／归档 | 归档用量、Key 标签、性能查询和更细时间范围 | live＋archive 一致快照、已删除 Key 和 first-byte／最终执行口径优先；不能用上游旧 TTFT 查询替代当前速度口径。核对 `dashboard*`、`analytics_helpers.go`、`gql/qb`。 |
| Schema／迁移 | 新字段、归档表、后台转换任务 | 以 Ent 生成和现有历史迁移为准；已发布迁移不可变，fork 新迁移采用 `beta12-fork.N` 版本并验证排序。核对 `internal/ent/schema`、`migrations`、`datamigrate`。 |
| 发布与来源 | 上游直接基线改变 | `release.config.json` 的 `upstream` 指向 looplj beta12，`inheritedFork` 单独指向 ChouUn；新 tag 使用 `v1.0.0-beta12-fork.N`，旧 `.syh.N` 只兼容读取。核对 `scripts/release/release.mjs`、`snapshot.mjs`、发布 workflow 和 release manifest；发布校验同时检查原始上游和继承 fork 的祖先关系。 |

### 重叠行为与回补记录

- 上游终态与本 fork 交付确认分别记录。供应商完成不能提前把客户端状态标为完成；失败／取消后的可信用量仍按当前计价快照入账。转换失败保留上游实际返回的模型名，不用该名称替换计价模型。
- 当前 sticky 候选失败后进入正常候选链，不套用上游在 sticky 渠道上重复尝试的行为；原有 429、地址超时切换、预算限制继续生效。
- 已删除 API Key 的历史用量仍保留。吞吐统计继续使用最终执行和首字节耗时；渠道表格保留当前最小宽度与虚拟列表，请求 Token 列保留共用明细组件。
- 渠道编辑取消／重开恢复重试次数和配额路由；新模型优先级校验仍使用 0–10，上游 0–100 用例已适配，不放宽后端约束。
- beta12 后的选定回补：`0fa12b22`（真实 usage 计数终态）、`e2759aad`（流式 usage 聚合）、`69f39b8d`（按实际传输协议选择端点）。本轮按当前实现适配回补，未将 beta12 后整个 unstable 分支纳入。下次上游包含这些提交时逐项判断是否已等效吸收，不能再次机械覆盖。
- 本轮没有新增或改写已发布的 schema/data migration 版本；Ent／GraphQL 生成文件已按合并 schema 更新。版本顺序与迁移调度覆盖 `.syh.19 → beta12 → beta12-fork.1`、重复启动跳过旧迁移，以及后续 `beta13` 的顺序。

后续人工演示反馈（2026-11-07）：本轮只修复渠道表头、补充用量成本列及缓存多用量归属问题；请求页布局／耗时保持合并前样式。完整缓存输入证据及旧窗口处理由用户明确留待后续；具体边界见本台账统计 topic 和[统计说明](zh/development/consumption-statistics.md#已知限制与后续修正)。新修复已随 beta12-fork.1 发布并完成双机部署；完整缓存待办仍未实施。

发布前依赖修复（2026-11-07）：首轮远端 Govulncheck 在根／llm 两模块确认 `GO-2026-6865` 可由 zstd 请求解压路径触达；根模块、llm及配置生成工具的压缩依赖统一升至 `github.com/klauspost/compress v1.20.2`。既有请求体解压／无效载荷定向测试通过；发版以修复后同提交 Test、Build、Lint、两模块漏洞检查成功为准。无 API、schema/data migration 变化，首版继续使用 beta12-fork.1。

发布前超时修复（2026-11-07）：Linux CI 的原有整体截止时间用例发现 `streamLifecycle` 的父取消回调可先于独立计时器，把 `Err()` 写为 `Canceled` 并丢失超时分类。仅在真实父截止时间分支等待内部计时器结束，等待期间继续响应服务器关机；客户端取消、交付确认及尾部用量收集规则保持。新增确定性父计时器先到／关机抢先回归，并复用原 Process 分类及流式生命周期测试；最终通过状态见本轮发布记录。无持久字段或迁移变化。

### 下一次原始上游同步

1. 从本地维护分支创建 `codex/sync-original-<版本>`，核对目标原始 tag 对应提交；比较 `v1.0.0-beta12..<目标 tag>` 的新提交、schema 和 data migration。
2. 使用保留双父历史的 merge；本表用于判断语义重叠，不能以“没有 Git 冲突”替代功能核对。
3. 优先检查上表代码路径及对应测试，尤其是 HTTP/WS、终态交付、计价预算、目录权限、归档统计和已发布能力字段；当前 fork 需求优先，无重叠部分吸收上游。
4. 更新 `release.config.json` 的原始基线，保持 `inheritedFork` 历史来源；新原始基线从 `fork.1` 开始，同一基线递增。更新本节的取舍、迁移、验证和剩余限制。
5. 提交与发布分开；新 tag、远程推送、镜像发布及部署按当次授权执行。

### beta12 合并验收入口

- 生成：修改 Ent／GraphQL 后在对应目录运行 `go generate`，检查生成文件与 schema 一致。
- 后端：根模块按受影响包运行 `go test -p 1`；`llm/` 独立运行 `go test -p 1 ./...`。
- 前端：使用 `corepack pnpm`，运行现有单元测试与 `tsc --noEmit -p tsconfig.app.json`；类型诊断需与 beta10 基线比较，不以清零全库历史错误为目标。
- 数据库：升级路径需覆盖 schema migration、data migration、归档／预算／缓存读取；不能只看 Git 冲突数量。
- 发布：先验证 `release.mjs` 的 `beta12-fork.N` 版本和双来源祖先关系，再由维护分支 Test 成功后发布；本地合并不自动推送或部署。

### 本轮验证结果（2026-11-07）

- Ent／GraphQL `go generate` 与根模块测试编译入口已通过；本轮未改变已发布迁移的行为或编号。
- 根目录 `GOMAXPROCS=2 go test -p 1 -json ./...`：48 个有测试包通过，API 包仅因一个 Windows 临时目录清理竞态失败。修复测试服务退出等待后，该用例 `-count=10` 全部通过；其他 API 用例沿用本轮通过结果。收尾对非流式模型证据及迁移调度补验通过。
- `llm/` 内 `GOMAXPROCS=2 go test -p 1 -json ./...`：44 个有测试包全部通过；真实服务测试按其环境条件跳过。
- 前端 `node --test --test-reporter=tap "src/**/*.test.mjs"`：537 项，536 通过、1 跳过、0 失败。后续端点稳定引用和调用参数调整的 57 项定向回归全部通过。
- `node --test scripts/release/release.test.mjs`：5 项通过，包含 beta12 新版本号、历史 `.syh.N` 读取以及同时包含两条来源历史的真实 Git 夹具。
- `corepack pnpm exec tsc --noEmit -p tsconfig.app.json`：仍有 94 项既有类型诊断，未宣称全量类型检查通过；本轮新增的端点调用参数诊断已清除。已有 beta10 对照为 168 项，后续不能把此记录视为零诊断基线。
- 独立 `gpt-6.1-sol / max` 复审发现并修复：WS-only 目录读取／OAuth／工具能力／来源优先级与保存、旧附加 WS 字段误改模型限制、Chat 多 choice 失败终态、snapshot 旧版本枚举与继承来源，以及发布说明漏项。目录 18 组合、官方快照及 Chat 持久化／协议转换回归通过；前端端点 41 项、正式发布＋snapshot 12 项通过。
- 三数据库实升：从合并前 `b742b9a1` 的完整 Ent 表定义创建旧库，14 张表填入合成的分组、Key、预算／账目、价格、请求、执行及用量；SQLite、PostgreSQL 16、MySQL 8.4 经两次 `NewEntClient` 启动后旧行全部保留，系统版本、旧超时、倍率／来源及退役 Wafer 记录清理符合预期。另通过真实 PostgreSQL 并发配额迁移与 MySQL／PostgreSQL 清理测试；PostgreSQL 原生 dump／restore 到第二个隔离库可恢复升级前版本、表结构及全部样本。历史备份转换和事务失败重试复用本轮先前全量测试证据。测试不使用生产数据。
- 真实浏览器：初始化／登录、渠道两入口取消重开与保存回读、250 模型筛选、150 请求状态数量已核对。主编辑和接口弹窗均保留目录资料、模型限制和重试值。修复依赖升级后渠道菜单与弹窗的鼠标锁冲突，关闭／保存后可连续操作。
- 慢总览缺口已补：本地只延迟 `GetDashboardStats` 12 秒，其余真实响应仍正常送达；Token、成本、每日概览独立显示，总览返回后恢复150条，未用伪造响应替代真实接口。此前 `.syh.19` 对这个场景的未验记录按历史保留。
- 性能专项：对照合并前性能方案，原会话 SQL、排行榜 SQL、虚拟列表、缓存／取消、金额格式器及静态资源策略保留；恢复普通 GraphQL 业务错误不重试。新增分析速度列统一最终执行＋首字节＋文本 Token，保留成功流的首 Token 等待口径，并入原维度聚合；旧数据行／金额／Token 不因缺测速证据而消失。前端性能契约15项、分析／仪表板／缓存定向 Go 回归通过。
- 本地 SQLite 12000 请求／14400 执行，7轮中位数：同维度三卡片由约40.1ms／3扫描变为12.4ms／1扫描，热缓存0扫描（计时精度内）；最快渠道41.0→32.0ms，结果一致。分析四维度复审前404.7ms／8扫描，修正后410.0ms／4扫描，计数／Token／费用一致；这是去除冗余与口径修正，不宣称实际耗时下降。合成规模样本不代表生产全站性能。
- `.github/release-notes.md` 与 CHANGELOG 的待发布部分、双语发版指南、本节及本地计划／复审说明同步。未运行 lint／build（项目规则）、收费供应商调用、发布或生产部署。
- 仍有94项既有类型诊断；模型API全量读取、分析多份全历史统计、分组成员额度逐行读取、会话正文预览等旧性能待办未扩大处理，后续仍须按具体规模评估。
- 自动验收容器及匿名卷已删除，本轮新拉取的 MySQL 镜像已回收；Docker Desktop 已恢复关闭，原有容器／镜像不删除。自动验收服务及页面已关闭。受管目录 `beta12-stage-review-20261107` 经固定清理脚本回收1116项，`cleaned=true`，保留其他任务根目录。用户随后要求单独保留的人工演示放在忽略目录 `.local/beta12-demo-20261107`，前端15173／后端18090，仅本机、全合成数据，独立于自动验收临时目录。人工演示验收结束后已按用户要求关闭前后端，15173／18090 无监听，专用服务进程已退出；演示数据库与截图保留。演示运行编译目录 `.local/beta12-demo-20261107/runtime/go-build1878386677` 的删除被自动审批拒绝（`blocked by policy`），目录留存，未改用其他删除方式。

## 上游同步记录

### v1.0.0-beta10（2026-09-09）

- 基线：`v1.0.0-beta7` → `v1.0.0-beta10`（上游 124 个提交），以 merge 合入，
  merge 提交 `7fdbd2ae`。
- 冲突：16 个文件。catalog 主题四个文件与两份 `providers.json` 快照直接取上游；
  `generated.go`、`internal/ent/internal/schema.go` 取上游后 `make generate`；
  `routeTree.gen.ts` 用 `@tanstack/router-generator` 重新生成；其余按 topic 手工拼接。
- 迁移：上游新增 `v1.0.0-beta9` data migration；schema 变化由 ent 托管，无冲突。
  注册顺序 `fork.1` → `beta8` → `beta9`，见「上游模型价格时间戳修复回补」。
- 验证：`go test ./...`（主模块）通过；前端 `node --test` 88 个通过；`tsc --noEmit`
  错误集合与上游 beta10 干净树一致（190 个上游既有错误，未新增）。未运行 lint、build
  与仓库 e2e 套件。
- 真机验收：本机 Docker（`axonhub:local`，SQLite）灌入三个验收 fixture 后，用一次性
  Playwright 脚本逐项核对渠道 tab 分组与计数、生图 tab 过滤与徽章、翻页无重复、
  新建/编辑对话框的 API 格式、两个分析页与模型页，21 项通过。过程中发现生图拆分的两处
  回归（列表字段、编辑同步），已在 `e18cc308` 修复。
- 逐项核对：

| Topic | 结果 |
| --- | --- |
| API 密钥费用分析、模型详情分析 | 上游改了分析筛选组件，自动合并无冲突 |
| 渠道 tab 按供应商聚合 | 上游 `aa8e7c81` 也补了 `ollama_anthropic`，已合一 |
| 生图渠道拆分 | 在上游重构之上重接；真机发现列表字段与编辑同步两处回归，已修 |
| Docker 镜像发布 | latest manifest 步骤冲突，保留 `${IMAGE}` |
| 模型目录后端热加载 | 上游版本为超集，fork 版本被取代 |
| 排序字段为零值时分页错乱 | entgql 版本未变，绕过仍需要；上游无新增分页入口 |
| Provider 模型成本可为空 | 上游未改，仍为 fork 差异 |
| 模型价格时间戳修复回补 | 上游 `beta9` 迁移与 `fork.1` 并存，测试 helper 改名 |
| 模型目录 schema 修复回补 | 与上游一致，无差异 |

- 模型目录后端热加载：上游 `4483c2e4`（PR #2263），fork 提前回补 `d6a605a1`；
  `7fdbd2ae` 合入后采用上游完整实现，不再有 fork 差异。`catalog_filter.go`、系统配置与
  provider 快照均以上游为准；模型页使用后端 `providersCatalog(filtered)`。
- 模型目录 `experimental` schema：上游 `6f729f7c`（PR #2305），fork 提前回补 `8c978c6b`；
  `7fdbd2ae` 合入后与上游一致，无 fork 适配、迁移或待维护差异。

## Feature Topics

### 上游并发慢上传的自动连接扩缩容（2026-11-15，rc1-fork.6 已发布并双机部署）

- 发布前云端测试发现响应 EOF 早于 WroteRequest 时有效证据被丢弃；修复同一试验内迟到写结果的计数，保留取消／失败、去重及版本隔离。补充确定顺序回归，真实 HTTP/2 用例等待上传回调后再核对诊断；旧实现复现失败，修复后相关用例重复20次及完整 httpclient／pipeline 通过，独立复审无新增P1/P2。
- 后端按原生 HTTP 客户端及实际目标地址隔离状态，默认一组；通过同一 HTTP/2 连接上并发且尚未传完的正文识别上传压力，不依赖渠道名、模型、机器或人工配置。慢样本要求已知正文至少64KiB、已获连接、上传至少2秒且完整大小／已过时间不高于256KiB/s；已完成上传的同类证据保留一分钟，仅在当前已有可识别且已获连接的HTTP/2上传时供新突发流量复用。
- 新请求优先选择在传上传较少的组。一次试增一组、至少间隔10秒、最多8组；新组在一分钟内两次完成不小于原样本的上传、取得非错误头且单位字节耗时降低至少25%后才允许继续扩容。无收益或证据不足时暂停一分钟，有其他可用组则等待在途响应结束后回收试验组；已空闲退役组立即释放名额和连接，不依赖空闲定时器，其他空闲组独立回收。扩容不是新增模型调用，不修改渠道／路由／超时或未知结果禁重放契约。
- 保留每组一个当前版本加一个收尾旧版本的上传超时恢复；迟到回调不能覆盖其他目标诊断，默认组空闲回收而试验组仍收尾时可恢复基础容量。显式连接总数限制、禁用复用、自管客户端／SDK／原生WS不自动扩容。没有持久缓存、schema/data migration或前端变更。
- 维护位置：`llm/httpclient/transport_adaptive.go`、`transport_pool.go`、`transport_progress.go`、`internal/server/orchestrator/request_transport.go`。成功慢上传及扩容摘要提升至info；无正文或凭据。升级上游时核对HTTP trace顺序、客户端身份／代理隔离、锁序、响应生命周期及原有恢复约束。
- 本地真实HTTP/2上传阻塞、不同连接扩容与复用、无重放、拒绝错误阶段扩容、可比样本验证、无收益退役／冷却、空闲缩容与响应保留、数量上限及旧恢复定向测试已通过；完整httpclient／pipeline包通过。已随fork.6发布并双机部署，观察到自动试验与无收益回收；长期性能收益尚未验证、未主动收费调用；本机CGO关闭且无gcc／clang，未执行race。独立 gpt-6.1-sol / max 审查与自检关闭两处P2：历史证据绕过当前协议／阶段检查、已空闲试验组未立即回收；补充回归及锁序复核通过，无剩余本地验收阻塞。实现与验证见[本轮记录（本地，不随Git分发）](../.agent/summary/adaptive-upload-implementation-20261115.md)。

### HTTP 上传超时后的连接池恢复（2026-11-14，快照已由 rc1-fork.6 替代并退役）

- AxonHub 自建原生 HTTP 客户端按实际目标地址隔离标准库连接池；仅在取得连接后、上传完成或响应头到达前的明确上传超时更换后续请求使用的池。旧池继续交付已有响应，每个目标最多一个当前池和一个待回收池；并发失败合并恢复，空闲目标按现有 idle timeout 回收。
- 新池完成正文不小于失败请求的上传并取得响应头后才解除连续恢复抑制，小请求成功不作为大请求恢复依据。更换池不新增重发，不改变渠道、地址、预算或超时配置；取消、响应等待超时和已禁用复用的客户端不据此更换池。
- 分段日志补充池版本、连接标识、复用状态、HTTP 协议和恢复状态；恢复与同等上传验证成功使用 info 日志，无正文或凭据。WebSocket 通过独立的 TLS 配置复制接口继承策略，不依赖底层 Transport 类型；外部注入客户端及 SDK 自管连接不接管。
- 维护位置：`llm/httpclient/transport_pool.go`、`transport_progress.go`、`llm/pipeline/response_phase_timeout.go`、`internal/server/orchestrator/request_transport.go` 和 Responses WebSocket 初始化。无持久缓存、schema/data migration 或前端调整。升级上游时核对连接生命周期、TLS 继承及原重试边界。
- 独立 `gpt-6.1-sol / max` 审查与自检完成：修复 HTTP/2 EOF 早于内部清理时遗留连接、诊断锁与标准库池锁反向顺序、早响应头漏掉上传成功、透明重试／307 重定向沿用旧证据及 HTTPS 代理双层 TLS 身份缺失。实际关闭在共享锁外执行，保留旧代占位直到关闭完成，并拒绝迟到拨号；定向回归通过。未执行 race 或生产效果验收。
- 源码 `641410e9916d27c7b5e9e50353a349ca21c21e3c` 已提交，Test／Build／Lint／Govulncheck 通过；[快照工作流 43605316825](https://github.com/Syh1906/axon-hub/actions/runs/43605316825) 的源码测试、双架构镜像和临时 PostgreSQL 启动校验全部通过。基线 `v1.0.0-rc1-fork.5`，快照 `snapshot-641410e9916d-43605316825-1`，镜像固定 `sha256:57c56585dbfe4b26f4b470c574cc87ceb341eec106985dc3fc0d9a0ea8611c11`，不创建新 tag／Release。
- 云悠于新加坡时间 22:51:22 完成基础验收，追加约 100 秒观察期间 4 条自然请求完成、无 ERROR／PANIC／FATAL，然后按用户授权更新泉哥；泉哥于 23:01:04 完成基础验收。两台版本、健康、34 项页面资源、匿名鉴权、数据库结构／关键编号集合和配置保持通过，重启数 0；仅重建应用，不备份数据库。临时配置副本与一次性任务清理，旧 fork.5 镜像保留。
- 实现及审查见[实施记录](../.agent/summary/connection-pool-recovery-20261114.md)，产物和部署边界见[快照部署记录](../.agent/summary/snapshot-connection-20261114.md)。短时请求无失败不证明线路优化已奏效；尚未在自然故障中观察到连接池恢复前后对照，仍需同机自然流量确认。

### 大请求分段超时与图片保真优化（2026-11-13，rc1-fork.5 已发布）

- 原生 HTTP 的连接／上传与响应阶段分别计时，默认沿用该次渠道的响应预算，上传完成后重新开始响应等待；0 值和父请求总期限继续生效。SDK／原生 WS 未报告 HTTP 进度时保留原响应计时。新增 `upstream_upload_timeout`，既有 524、本地首事件／响应超时、取消和发送后未知结果禁重放保持可区分；未新增按大小选路或改变生产超时配置。
- 所有分组的聊天正文在直通、恢复、覆盖和传输规范化后进入统一保真优化。仅压缩静态、无数字签名 PNG 的原始 IDAT 扫描行；像素／尺寸／元数据不变，只采用更小结果。按项目隔离的有界内存缓存复用结果，限制并发、单图展开量与每请求额外处理预算；其他格式、加密状态和独立图片编辑输入保留原样。优化后同步实际出站记录与续聊快照。
- 图片摘要补齐 Responses 工具图片、Anthropic tool_result、Gemini 内嵌图片及生成图片结果计数；新增正文类别数字摘要。优化前后任一正文较大或执行失败／流未完成时，结构化日志记录上传完成证据、连接／上传与上传后响应等待时间，不记录提示词、图片或凭据。自动聚合流在首次失败落库前保留阶段超时原因，避免误记取消；响应头、首事件及完整结果等待均有真实本地 HTTP 回归。旧 marker 字段继续兼容读取，无 schema/data migration。
- 维护位置：`internal/pkg/requestpayload/`、`llm/httpclient/transport_progress.go`、`llm/pipeline/response_phase_timeout.go`、`internal/server/orchestrator/request_transport.go`。核对 HTTP/WS 适配、恢复后的最终正文、首事件计时和错误来源；不要把阶段 deadline 写进可变的 context Deadline。
- 独立审查补齐 Vertex 原生 HTTP 请求复制的进度回调、Gemini／Antigravity 已定义正文位置及系统文本；带 Gemini 签名的图片历史只计数，保持原始编码。统一计时日志允许失败时从 debug 提升到 info 一次；响应处理后才合成的超时在重试前通知错误观察者，已验证前次执行失败、备用执行完成。上述修正有定向回归，未扩展客户端、选路或生产配置。
- 本地 requestpayload、httpclient、pipeline、Responses 转换器及 orchestrator 回归通过；biz 图片摘要与恢复相关定向回归通过。原 Go 编译缓存出现工具链崩溃，隔离缓存后相同工具链验证通过，本地未运行 lint/build；后续同提交云端检查及双机更新已完成，见上方 fork.5 发布条目。真实上游合成图片对照不使用业务正文；结果与命令见[实施记录](../.agent/summary/large-request-optimization-20261113.md)。

### moego 图片与 Responses HTTP 局部试用

- 状态：已实现并通过离线对照和定向回归，未发布、未部署。
- 固定 `github.com/MoeForge/moego v0.1.0-alpha.1`：OpenAI 图片请求中的 Base64 编解码使用 `base64`；Responses HTTP 的 `previous_response_id` 检查和删除使用 `ojson`。保留既有请求克隆、正文与错误处理规则，其余库调用及参数覆盖循环不变。
- 独立 `cmd/schema` 模块同步记录同一版本的间接依赖及校验和，避免其经主模块导入 OpenAI 转换器时缺少依赖记录；2026-11-02 分支 CI 的配置生成器构建暴露该遗漏，修正不改变运行逻辑。
- 代码：`llm/transformer/openai/image_outbound.go`、`llm/transformer/openai/responses/http_executor.go`；主模块与 llm 模块依赖及校验和同步。
- 无 schema migration、data migration、缓存形状或持久 fixture 变化。Windows/amd64 快速基准与局部回归通过，未测 Linux/arm64 或整体负载；数据、命令及限制见[离线试用记录](../.agent/summary/moego-offline-trial-20261102.md)。同步上游时核对这两处实现及固定依赖版本。

### 后台清理与长期存储维护

- 后台清理超时修复（fork.44）。`internal/server/gc/` 先按时间和编号分页，再核验当前批次的保护条件。批次超时会缩小批量，连续超时或长期无进展会自动暂停。`internal/server/biz/usage_archive_execution.go` 分批归档执行统计，归档齐全后才能删除请求或用量明细。各类别完成后在原任务中保存扫描范围，自动任务优先处理新到期数据，再轮流补查历史。沿用原任务键和现有索引，无需数据库迁移。
- 合并上游时核对 `maintenance.graphql` 和存储策略进度卡片的字段，复验同时间分页、整页受保护、超时回滚与恢复、增量边界和历史补查。设置隔离测试库的 `AXONHUB_TEST_PG_DSN` 后运行 `TestCleanupDeepPagesPostgres`，检查深分页和关联保护查询的实际访问行数。运行规则见下方中英文维护手册。

- 图片数字摘要（已随 `.syh.14` 发布）：开启请求正文保存时，按接入与渠道日志实际保存的正文，分别在原有标记中保存图片次数、内嵌次数、编码总字节和最大单图编码字节；HTTP 续聊恢复的历史也计入，不等同于本轮上传量。不保存内容／地址／文件 ID，不扩大缓存。超过 5 MiB 或正文过期后摘要仍可由正文接口读取；随正文标记清理，不能等同于 5 分钟期限。旧 marker 的可选字段兼容，无迁移。代码与回归：`request_payload_summary.go`、`request_payload_summary_test.go`；中英文存储手册同步，前端未新增展示。

- 正文短缓存（未发布）：新请求／响应／分片使用有期限、大小、容量和数量限制的 gzip 缓存，Responses 续聊与调试副本分开。实现为 `internal/pkg/payloadcache/`、`internal/server/biz/request_payload.go`；开关、旧正文和二进制资源边界见下列中英手册。仅改变新增留存，不自动清理历史正文或缩小数据库文件。无新增 data migration，既有正文保持可读；定向回归和独立审查记录见[本阶段汇总](../.agent/summary/request-stage-review-20261101.md)。

- 清理任务的使用与运行边界见
  [中文维护手册](zh/guides/storage-maintenance.md)及[英文维护手册](en/guides/storage-maintenance.md)。
- 请求/用量默认 60 天，精简统计 365 天；正文 7 天、分片/探测 3 天，均可配置。
  新初始化启用清理；升级保留已有显式设置。活动请求、未结算预算、保留追踪及必要统计引用受保护。
- 自动/手动共用数据库持久任务、CAS 互斥和租约。批次与进度同事务提交，支持离页执行、
  暂停/恢复、重启续跑、超时等待和连接负载退让；不执行在线全库压缩。界面提供影响、候选条数、
  数据库/表和磁盘占用；未知释放空间不伪造数值。
- 明细清理先存精简统计，排行榜、自助用量和仪表板读取 live + archive；一致快照避免跨清理提交重复计数。
  无密钥用量归档后保留空值查询语义，不占用密钥前十名位置；请求数、Token 和成本榜须在归档前后一致。
  新 Ent 表 `usage_archives` 和执行时间索引由 schema 生成管理；没有新增手工 data migration，
  未修改既有迁移。同步上游需核对该表、唯一 source 索引与归档查询权限。
- 通用 `scripts/maintenance/` 提供容量/WAL 状态检测、PostgreSQL 单库逻辑导出、校验、仅新库导入、
  导出保留及 systemd 示例；本阶段不实施异机完整灾备。导入按源库未压缩量检查真实目标卷；
  OS 锁和本机进程组超时用于防重复与取消。页面业务 JSON 仍是部分数据迁移，拒绝无实际写入的 database 目标，
  不宣称包含新归档或完整数据库；其既有并发和失败反馈限制见手册。
- 验证：相关 Go 定向回归、Python 8 项、8 个真实并发提交复用同一任务、SQLite 隔离后端重启续跑、
  真实界面进度回读通过；按用户指定 `gpt-6.1-sol / max` 独立审查。未运行 lint/build；
  未做真实 PG/MySQL 大库或生产性能验收。真实部署资料与截图保留在忽略目录。
- 阶段复审修正：普通 HTTP 下手动清理使用现有 `nanoid` 生成提交编号；PostgreSQL `55P03` 锁等待超时
  转为等待并延后继续，其他错误仍失败；归档空密钥不挤占排行榜。新增定向回归覆盖锁竞争回滚和续跑、
  三种密钥榜归档前后的一致性。未新增 schema/data migration。

### 网页完整部署迁移

- 状态：已实现，真实 PostgreSQL、页面验收及独立复审通过，未发布、未部署。
- 现有备份页新增单文件流式完整导出、上传校验、确认后后台导入新库，保留原 JSON 分类入口。
  当前只支持 PostgreSQL → PostgreSQL；外存单独迁移，目标必须无业务数据，连接切换由运维确认执行。
- 主库会话锁、持久状态与执行者标记防重复及旧任务覆盖；不自动重放中断恢复。
  Cookie 下载票据绑定所有者和文件，上传/下载内存有界，固定 GNU TAR 支持大于 8 GiB 的文件。
- 原生恢复使用临时受限登录角色，恢复后整理也保持该身份；源包必须可信。
  完成后移交对象、清理临时角色；失败收尾重试，保留新库而不自动删除。
- 配置、临时文件 TTL、真实卷余量、代理及版本限制见[维护手册](zh/guides/storage-maintenance.md)。
  Dockerfile 默认交付 PostgreSQL 17 客户端，可选客户端包；无新增 schema/data migration。
- 上游同步须核对 backup 页、原生工具交付、systems 键、登录签名与启动迁移契约；
  不将 CLI 两文件格式和页面单文件格式混为一个接口。
- 验证：PG17完整导出/导入、来源账户在恢复应用登录、并发防重复、任务接管、角色收尾和过期回收通过；
  桌面/窄屏与刷新后等待上传复用通过。未做生产大库/跨主版本或镜像构建验收。

### Codex 目录与客户端传输选择

- [持续模式](zh/guides/codex-integration.md#自动同步与可选手动覆盖)沿用所选目录声明的 `persistent`。合并上游时核对普通推理档位覆盖、关闭推理、路线限制和持续任务时间配置。Codex `0.177.1` 使用 `reasoning.effort=disabled`，可同时发送 Fast 的 `service_tier=priority`。升级客户端时分别核对这两个字段。

- 待发布。模型目录沿用基础目录的展示名、排序值与模型页覆写，排除禁止 Responses 入站的关联。固定定义保留按实际型号保存的路线能力及手工限制。渠道省略的工具和输入能力继承基础值，明确限制按可见路线收窄。Node REPL 自动审查取严格要求。加速档保留基础目录的名称和顺序，须有当前密钥可按原档转发的渠道。继承速度策略时同时核对通用请求体覆写，避免把实际降档的路线计为支持。

- 基础目录可在官方源码、公开 HTTPS 订阅和本机快照间切换。同步管理只替换基础目录，合并上游时回归来源互斥、预览后确认、最低客户端版本差异、旧客户端的本地发布快照、共享数据库副本的过期写入，以及模型和渠道覆写顺序。[配置说明](zh/guides/codex-integration.md#选择基础目录来源)

- Codex 选择器展示已选模型定义的 `display_name`，缺失或为空白时显示对外请求 ID。使用密钥别名时，客户端仍用别名发请求。[目录配置说明](zh/guides/codex-integration.md)

- Page 上下文按渠道兼容（2026-11-10，已发布快照并部署双机）：新增默认关闭的 `settings.transformOptions.codexPageContextCompatibility`，在具体 Responses 渠道出站前，将已识别的 `agent.codex_apps_open_page`／`codex_apps_selected_page_part_N_of_M` 独立通知表达为明确标注不可信来源的文本，保留原字段、内容、顺序、分片及空状态清除含义。普通工具与跨聊天投递保持；不造调用编号、不自动更换传输。透传、重建、历史重放及重试隔离共用该边界，执行记录保存实际发送正文。同步上游时核对中间件顺序、GraphQL 设置输入/输出和渠道表单读写链，不能恢复为全局改写或只修重建路径。无数据库迁移，旧配置默认为关闭；使用方式见 [Page 兼容说明](zh/guides/codex-integration.md#page-上下文的渠道兼容)。

- 部署验收：快照 `snapshot-f75f10494a40-42771143170-1`，源码 `f75f10494a40e04f4bec663cb7dc4a402ceabf99`，[构建任务](https://github.com/Syh1906/axon-hub/actions/runs/42771143170) 的源码测试、双架构构建和启动检查全部通过；[固定镜像清单](../output/implementation/snapshot-page-context-20261110/snapshot.json)。云悠、泉哥依次更新并通过健康/版本/资源检查，两台圆圆通过管理页面开启且刷新回读保持，其他设置摘要一致。泉哥自然请求执行 #74734、#74746 含兼容转换标记并完成；未额外重放收费请求，不表示所有模型/计费均已验证。下载期间出现分发连接低速与同步命令超时，改为一次性任务按收据接续；没有变更镜像来源或生产网络配置。本轮配置副本和拉取日志已清理，旧镜像保留。

- 本次快照准备修正（2026-11-10）：发布编号下限升至 5 后，历史 `fork.1` 被 `snapshot.mjs` 的遍历校验误拒绝。现在下限只约束所选基线，历史仍按原格式验证并检查更晚编号；不降低正式发布/快照基线的要求。新增真实 Git 历史回归，快照脚本 8 项通过。没有变更镜像身份、迁移限制或正式 tag。

- 官方发布快照与继承覆盖（2026-11-07，已随 `.syh.19` 发布并部署双机）：公开读取 OpenAI Codex 对应 rust-v tag 的完整 models.json，内置 0.166.0／0.167.0 两份带来源和摘要的快照；请求触发下载，按版本存入现有 systems 表，不依赖推理渠道、不携带凭据、无新增 schema/data migration。缺定义或同型号思考档位不足时按对外 ID 精确兜底；失败保留已验证历史，支持离线及固定版本回退。模型级 mode=inherit 保存差异并跟随来源，原完整定义与 DeepSeek 等第三方资料继续支持。工具协议、实际型号能力及 Key 权限仍独立约束。继承覆盖先参与工具兼容筛选，预览按最终选定基线重算来源差异；官方 JSON 禁止换行转换以保持摘要。两项审查缺陷已有修前失败及修后通过的定向回归。说明见 [Codex 集成指南](zh/guides/codex-integration.md#官方发布快照兜底与回退)。

- 推理资料选源与合并修复（2026-11-07，已随 `.syh.19` 发布并部署双机）：自动目录先按既有工具协议规则筛选能服务当前 Key 可见路线的资料，避免更丰富但不兼容的来源使模型消失；导入预览仍展示关联来源供管理员核对。客户端资料筛选与实际型号能力复用使用独立列表，保留别名上下文等完整来源证据。两者在同一实际型号内优先选择非 `none` 档位更多的完整资料，同数沿用稳定来源顺序，精确目标优先于别名。推理列表、默认值及动态更新声明作为模型级资料，不再被其他来源的 `none` 或空列表抹掉；手动定义以保存的基线为准，显式 `limits` 仍取交集，删除 Ultra 对应实际档位时一并删除 Ultra。上下文等其他能力、权限和推理参数映射保持原规则，无 schema/data migration，不新增目录路由门禁。通用于 Terra、Luna 等模型，不硬编码型号；全部来源缺失时仍不能生成完整定义。此规则替代下项历史上的逐路线 Ultra 继承限制。旧实现对照复现选源和档位被抹除的问题；定向 Codex 目录回归通过，覆盖 Terra／Luna、别名、Key 可见路线、停用来源、手动基线及显式限制。双机真实 CLI 目录解析及管理预览已通过，未执行收费推理。同步上游时保留选源、手动覆盖、人工限制与路由权限的区别，详见 [Codex 集成指南](zh/guides/codex-integration.md#自动同步与可选手动覆盖)。

- Ultra 目录聚合修复（2026-11-04，已随 `.syh.17` 发布并部署）：按所选客户端资料声明的 `multi_agent_reasoning_effort` 判断缺少 Ultra 标签的路线；仅在全部路线能力与人工 `limits` 合并后仍支持实际档位时继承 Ultra，避免来源标签差异隐藏可用选项，也避免混合映射或限制导致错误继承。未知映射不补造能力，所有路线原本均声明 Ultra 的行为保持不变；不改缓存、渠道关联或推理请求，无数据库迁移。覆盖自动／手动目录、Key 可见路线、来源不可变、三路线与限制回归；本机 `0.166.0-alpha.6` 客户端通过模拟接口核实实际请求参数，未验证供应商真实推理。同步上游时核对客户端映射语义，规则见 [Codex 集成指南](zh/guides/codex-integration.md)。

- 手动目录随模型配置生效（2026-11-04，已随 `.syh.17` 发布）：启用且对当前项目和 Key 可见的模型使用已保存定义；新增渠道或实际型号映射未命中 `routes` 时继承模型定义，取代下文原先的未确认路线门禁。渠道覆盖可省略；未声明上下文的渠道不会清除其他可见渠道已声明的上限。推理路由和协议检查不变，无数据库迁移。同步上游时核对新增渠道无需重导、已声明上下文限制仍生效，以及项目权限不能被目录定义绕过。

- 断流重试补齐（2026-11-04，本地已验证，待发布）：结构化错误码 `upstream_stream_read_error` 且无可用 HTTP 错误状态时，复用现有输出前重试和预算；加密历史继续绑定渠道、地址及凭据，已输出或发送结果不确定时不重放。`orchestrator/retry.go` 及新增 `responses_retry_recovery_test.go` 覆盖同来源恢复、已输出、不确定发送、无预算及预算耗尽。无数据库迁移，供应方内部断流原因仍未知。见[实现与验证记录](../.agent/summary/upstream-retry-cooldown-20261104.md)。同步上游时保留精确错误分类与安全重放条件，不把任意流错误视为可重试。

- 手动目录兼容及缺资料分类（2026-11-03，本地已验证，待发布）：`clientVersion` 保留导入来源含义，不再与请求版本强制相等；继续校验定义格式、当前 Key 权限及已确认路线。没有 Responses 目录的渠道直接视为无资料，普通 OpenAI 名单按原缓存规则记为无资料，单纯缺资料不再发故障告警；鉴权、网络、损坏定义和未确认关联仍保留告警，省略数量及全部缺失时的 503 不变。定向目录回归、旧版 `0.165.0` 与内置 `0.166.0-alpha.5.1` 对泉哥现有 DeepSeek 定义的真实解析通过。无数据库迁移，未改生产配置；不能据此承诺所有客户端格式都兼容。见[实现与验证记录](../.agent/summary/catalog-error-flow-20261103.md)。同步上游时保留版本来源与格式兼容的区别，以及资料共享不授予推理权限的边界。

- 目录上下文配置（2026-11-03，已随 `.syh.13` 发布）：模型页配置默认／最大上下文；渠道“模型上下文”独立入口按具体型号逐字段覆盖，留空动态继承模型配置。仅填最大值时默认取最大值，两层未配置保留上游行为；每条可用路线解析后再合并共同范围，自动目录及已有手动定义均适用。仅增加现有 JSON 设置及 GraphQL 字段，无 schema/data migration，不固定 `872000` 或其他模型数值。维护时核对模型／渠道保存回读、清空继承、Key 可见路线与来源缓存不可变性。说明见 [Codex 集成指南](zh/guides/codex-integration.md#配置目录上下文)。

- 目录刷新超时修复（2026-11-02，已随快照 7f592ffb 部署）将远程刷新总预算调整为 3 秒，优先内联及明确目录来源，再探测普通接口。有效普通名单的缺资料结果遵循上游缓存控制和现有身份／版本隔离，减少重复网络等待。缓存仅在进程内增加错误分类，权限仍逐次计算。慢来源排队、缓存控制、旧定义和模型合并定向回归通过，本地真实 Axon 与 App 内置 Codex 冷读取 10 个测试模型耗时 3.08 秒。见[本地修复记录](../.agent/summary/catalog-deadline-align-20261102.md)。

- 跨聊天投递修正（2026-11-04，已随 `.syh.17` 发布）：Responses 同协议转换保留工具输出项原始 `type`、自身 `id` 和 `namespace`，让支持独立工具输出的上游收到完整的 `codex_app.send_message_to_thread` 信息；没有本聊天调用的投递仍保持无 `call_id`。同时保留仅通过 `previous_response_id` 关联的 `custom_tool_call_output` 类型。沿用实际调用编号、消息角色和传输选择，无迁移。同步时保留[HTTPS 直连与 WSS→HTTPS 回退的两轮投递回归](../llm/transformer/openai/responses/transport_executor_test.go)和[自定义工具续聊回归](../llm/transformer/openai/responses/outbound_integration_test.go)。本地包测试通过；生产上游对接收正文及下一轮续聊的支持仍待业务验证。见[服务端证据与受控对照](../.agent/summary/request24042-diagnosis-20261104.md)。

- 自动目录与工具结果修正（2026-11-02，已随 .syh.12 发布）已接入免手工导入的自动路径，按具体型号稳定选源、优先共享相同实际型号的资料，缺资料的别名按模型页关联继承、实时筛选权限和已知能力，并按客户端版本刷新。手动定义作为可选覆盖保留。目录与推理共用逐型号协议选择，自定义工具请求排除无法承载它的路线。Responses 工具结果回写已读取的 `ToolCallName`，修复原始输入仅有名称时转发丢失识别信息的问题。无 SQL 迁移，已随 .syh.12 部署至两台生产。维护时保留自动／手动、同型号资料复用与 Key 路由权限的边界。[本轮实现及验收](../.agent/summary/codex-auto-and-tool-name-20261102.md)。

- 生产目录复测修正（2026-11-02，已随 .syh.12 发布）：确认 `.syh.11` 的管理端导入仍把同一正则下的多个具体型号和各来源客户端工具设置强制比较，真实的补丁工具、搜索模式、多代理及字节／Token 截断差异导致预览失败。修正为逐公开型号保存完整客户端基线，列出 `sourceDifferences` 待管理员核对；来源能力仍逐路线保存并按当前权限合并。Key 别名按目标型号选基线，客户端截断策略不再混入渠道能力。旧单模型定义及已发布路线快照继续可读，无 SQL 迁移；已随 .syh.12 部署至两台生产；认证后的真实目录内容和实际推理仍未复测。

- 多渠道目录修复（2026-11-02，已随 .syh.11 发布）：模型 `settings.codexCatalog` 保存管理员确认的完整模型定义、精确客户端版本和渠道／实际模型绑定；管理端支持从现有来源导入预览、确认应用、保存回读与清除。目录读取不再依赖已确认渠道逐家提供目录，逐路线保留来源能力，到请求时按当前 Key 可见候选合并限制；新关联需重新确认。无数据库 schema/data migration。按 ID 合并推理／服务档位、保留未知元数据、校验已知字段及完整嵌套消息、隔离远程坏记录；来源刷新并发 4、总预算 10 秒，错误响应也返回省略数量。独立 `gpt-6.1-sol / max` 审查、自检、真实管理页联调及 CLI 0.166.0 直连本地 Axon 目录通过；生产服务已升级，真实渠道定义及收费上游未验收。验证与限制见[实现记录](../.agent/summary/codex-definition-20261102.md)。

- 续聊恢复补全（2026-10-31，待提交）：逐轮恢复增量祖先，超 1 MiB 历史可用而不强制入缓存；缺失 / 循环不拼部分历史，读取异常只阻塞必须本地恢复的路径，原生 HTTP 可保留编号。当前参数与计费模式不继承旧轮次。无迁移；回归覆盖缓存过期、多轮工具顺序、Key / 项目隔离与取消。本地真实网关完成超限三轮恢复及 WS→HTTP 验收，证据见[本轮方案与验收](solutions/openai-service-tier-billing-20261031.md#12-实现与验收结果)。

- WS 中断与 HTTP 续聊修复（2026-11-02，已随 `.syh.13` 发布）：接入本机 Codex `0.166.0-alpha.5.1` 实际发送的 `response.interrupt`，按连接／响应确认并在完整输出项边界停止上游调用，支持显式丢弃未完成项目、迟到中断和多流隔离。中断快照在取消后保留已完成的推理／工具项，供 HTTP 续聊恢复；落盘仍受正文存储开关与 Key／项目隔离约束，不把普通失败保留为完整历史。不改渠道 WS 能力选择、握手回退或发送后禁止重放的边界，无数据库迁移。验收包含原错误回归、真实 HTTPS/SSE 的未启用 WS 与握手拒绝两条路径、原生 WS、本机真实 Codex 的追加输入至完成流程、续聊快照与重启回读；未调用收费上游或部署生产。详见[实现与验收记录](../.agent/summary/ws-http-interrupt-20261102.md)。

- 状态：已实现并完成本地验收及独立复核，现已纳入 rc1-fork.1 发布部署。真实供应商验收限制见本文顶部。使用说明见 [Codex 集成指南](zh/guides/codex-integration.md)，页面证据见 [渠道配置](../output/implementation/axon-catalog-ws-20261031/channel-options.png)及 [WS 回退诊断](../output/implementation/axon-catalog-ws-20261031/ws-fallback.png)。
- 新增 `/codex/models`，保留 `/v1/models`；目录元数据来自渠道可信 URL 或完整 JSON，按项目、Key、公开模型与别名筛选。缓存不绕过权限，不凭名称补造能力，多路由仅公布共同能力。
- 2026-11-10 WS 同流续接恢复（基于原始 rc1，已随 rc1-fork.1 发布部署）：修复主动中断后历史已保存但当前流查不到响应 ID 的断点；原生 WS 和 HTTP 桥接统一登记可恢复历史。原生请求按不可变轮次段共享先前历史，正常续接保留同一连接、原 ID 与增量；网关发送前已确认连接失效时，只有完整历史才展开为无旧 ID 的新请求。现有 64 MiB 连接预算计入段／索引开销，超限不阻塞仍有效的原生增量；缺失 ID 不再触发无效新握手。保留插件与渠道处理、实际执行正文、租户／连接／流隔离和发送后未知结果禁重放。无 schema/data migration，不含跨流分叉或 `response.steer`。同步上游时核对 `responses_attempt.go`、`responses_capture.go`、`responses_origin.go`、`responses_lane.go`、`responses_snapshot.go` 和 WS executor；验收与性能限制见[实施记录](../.agent/summary/ws-continuation-rc1-20261110.md)。 独立 `gpt-6.1-sol / max` 审查发现并修复：完整历史仍被旧凭据绑定拦截、晚恢复仍被执行来源门禁拦截、非 Responses 转换中断误认证空历史；凭据只解析一次，严格绑定仅在同流完整历史实际展开后解除，转换协议不新增续接能力。
- 渠道新增 `supportsWebSockets` 能力声明，客户端 HTTP 始终走 HTTP；客户端 WS 可走 WS 或桥接 HTTP。仅发送前的安全握手失败可降级；续聊恢复完整历史，缺失历史明确报错；发送后的未知结果禁止自动重放，包括超时和解码错误转换。
- 渠道页新建可配置 Responses 端点的渠道时，“支持 WebSocket”默认勾选，可手动关闭。编辑和复制时按来源渠道配置回显。xAI 订阅固定使用官方 HTTP 端点，隐藏此开关。
- 普通 Responses 开关回读修正（2026-11-10，本地验收及独立审查通过，已随 rc1-fork.1 发布）：主编辑窗口和接口编辑器同时识别独立 `openai/responses-ws` 与已发布的能力字段；取消勾选会移除独立 WS 接口，明确草稿优先于旧默认 WS，保留 HTTP 的地址、路径、目录及其他接口。页面明确发送前回退与发送后结果未知的区别；补充 `1013: no available account` 不重放回归。安全回退继续沿用同一请求／执行记录及同连接 HTTP 降级，不把账号暂不可用解释为不支持 WS，不自动改写渠道能力。无数据库迁移。
- 请求诊断记录客户端协议、实际上游协议及回退原因；列表默认顺序改为 ID、渠道、模型、服务商，旧列配置只交换相关两列，保留其余排序。
- 数据影响：仅扩展现有 endpoint/selection JSON 和 GraphQL 字段，无新 schema/data migration；兼容读取已发布的 `transport` 与 WS URL，显式新布尔值优先，新保存清空旧 transport。
- 验证：相关六个 Go 包、25 项定向前端测试、真实 Codex 0.159.2 目录解析、本地 HTTP/WS 双轮联调和浏览器操作通过。最终全库 TypeScript 基线与工作区均为 170 条诊断，本次新增为 0。未接入生产、真实收费上游或外部数据库；未执行 lint/build。
- 上游同步重点：Codex ModelInfo 元数据、Responses executor/超时重试边界、会话恢复、渠道 JSON 与 GraphQL 查询保存链、请求诊断和列顺序持久化。
- 独立复核：按用户指定 `gpt-6.1-sol / max` 审查并完成自检，修复官方 OpenAI 默认目录地址、endpoint `#` 规则、恢复默认后的 JSON/WS 状态与旧大写 WS URL 识别；补齐停止重试原因文案。官方渠道无需额外后台目录配置，第三方需要上游具备完整目录；客户端仍须设置 `model_catalog_url`。按追加需求，API 密钥名称单元格和请求调用方改为分组第一行、密钥第二行，保持原筛选行为。页面证据：[密钥分组优先](../output/implementation/axon-catalog-ws-review-20261031/key-group-first.png)、[请求调用方分组优先](../output/implementation/axon-catalog-ws-review-20261031/request-group-first.png)、[目录重置回读](../output/implementation/axon-catalog-ws-review-20261031/catalog-reset.png)。

### 密钥与分组金额预算

- fork.59 起，按 Token 计价的文本生成采用[正余额准入和在途预留](zh/guides/cost-tracking.md#余额和在途预留)。无其他占用时允许预估超过余额，按实际费用结算，超额没有固定上限。已确定的固定费用仍须提前覆盖。无需迁移。
- 同步上游时核对[预估数量](../internal/server/biz/budget_pricing.go)、[批量与多候选](../internal/server/biz/budget_output.go)、[两级额度检查](../internal/server/biz/budget_admission.go)和[流式拒收](../internal/server/orchestrator/budget.go)。保留正余额大请求、同组并发、取消等待、原始输出上限、续聊、明确拒收与迟到结算回归。

- [额度重置](zh/guides/self-usage.md#重置分组或密钥额度)支持从分组和成员金额直接操作，高级设置按周期分别选择策略。旧客户端省略 `BudgetResetInput.options` 时沿用原来的固定周期重启和临时加额清除规则。
- 同步上游时核对 [Clock](../internal/pkg/budget/window.go) 的跳过一次刷新区间和滚动整期起点。沿用原预算 JSON，无需迁移。旧版无法识别新计划，启用前应统一升级所有计费实例。回归覆盖准入、结算、批量余额、临时加额原截止点、自助页及备份恢复。

- 2026-12-24（rc1-fork.52）未指定输出上限且余额不足时，按[计费说明](zh/guides/cost-tracking.md)计算最低预留。同步时核对普通请求、完整历史续聊和发送前重新定价都使用同一份报价。锁定账户后按密钥和分组中较小的可用金额预占，保留明确上限、固定费、阶梯价、最低金额边界和实际费用超出预占的回归测试。预估调整沿用原预占字段，无需改账。

- 2026-12-12 输出费用预留调整（rc1-fork.40）。未指定输出上限时，按模型上限与 8,192 个 Token 中的较小值预留。请求指定的上限和渠道覆盖优先，生成长度和实际结算不变。预估超过可用余额时，HTTP 429 保留 `insufficient_budget`。余额仍为正时，消息会列出预估、可用和暂占金额。同步时核对 `budget_pricing.go` 的模型快照、模型查询和最终请求字段，包括 Gemini 及 Antigravity 封装中的 `generationConfig.maxOutputTokens`。保留密钥与分组并发暂占、临时加额和超额结算测试。无需迁移或改账。详见[计费说明](zh/guides/cost-tracking.md)。

- 2026-11-16 图片预算预估修复（已随 rc1-fork.7 发布并更新双机）：最终请求按已有协议图片识别排除图片编码／URL 的文本长度，图片沿用每张 128 token 的粗略预估；普通文本、工具内容及最终输出上限继续计入。通用输入、缓存读取／写入与分模态输入统一按最高候选费用预留一次，固定费用保持另计；只有存在输入分摊时才采用最高可达阶梯单价，单一普通输入保留原阶梯计算。复用 `requestpayload` 并避免逐字段重复扫描大图片；不新增图片解码、外部计价服务、数据库迁移或生产改账。预算、完整请求流程及图片保真定向测试通过，独立审查发现的单一输入阶梯回归已修复并补验。31 MB 合成请求五次采样中，启用正文保存时对应的摘要检查加预算预估约 126→127 ms，仅预算约 22.78→73.79 ms；不泛称所有请求性能持平，也不外推线上吞吐。维护时核对 `budget_pricing.go`、`requestpayload/parts.go` 及预算定向回归；行为与限制见[计费说明](zh/guides/cost-tracking.md)。

- 2026-11-04 重启遗留预留修复（本地实现，未发布／部署）：为 `BudgetCharge` 增加可空 `owner_token`、`owner_expires_at`，预留时建立归属、持续续期，使用主库时钟和原账户事务锁确认失效后回收；所有持有预留的记录（包括旧版无归属记录）避开启动年龄清理。收尾再次核对归属，禁止撤销后立即返回 500 所触发的自动重放；已输出的流保留原重放限制。本地预算错误不记供应方失败、不触发密钥停用／删除规则。释放占用不推定未知费用为零，晚到结算及视频任务保持原契约。备份同步三项归属／释放字段，并修正已释放 unknown 的预留一致性计算。Ent 自动加列，未新增或修改已发布 data migration；已核对直接上游 `b205ae8e` 无此预算表。验证与生产遗留处理边界见[本阶段记录](../.agent/summary/budget-ownership-20261104.md)。

- 未发布的一致性修复：尝试结束独立释放临时预留，迟到有效费用与原用量行在同一事务补齐，保持结算幂等。失败／取消／进行中的请求不能仅凭固定价格被推算收费；空价格不冒充零价。异步终态保存后释放占用，旧任务缺少预算任务记录时从执行信息恢复；在途任务保留预留，已确认终态不重复轮询。恢复查询及状态更新回读不取大正文，无证据且已释放的记录不反复占用核对队列。
- 本次 schema 增加可空 `reservation_released_at`，由 Ent 升级，未修改已发布迁移；直接上游 `b205ae8e` 不含此 fork 预算表，后续同步仍需核对冲突。实现为 `budget_{admission,settlement,recovery}.go`、`usage_log.go`、`video.go`；复现、通过记录及最后 SQL 断言未重跑的限制见[本阶段汇总](../.agent/summary/request-stage-review-20261101.md)。未改生产额度或历史账单，生产 PostgreSQL/MySQL 升级仍未验证。

- 2026-10-31 正则预算故障复核（待提交、未部署）：线上 `.syh.7` 未指定最大输出量时漏读正则模型卡上限；当前分支已有选路卡片输出上限快照传递，新增完整准入用例验证正则卡 128000 + 显式渠道价可正常发送 / 结算。本轮修复本地 `BudgetDenied` 被误标为上游 HTTP 响应，拒绝记录不再伪造上游状态。已做有界同类查询排查，详见[独立复审记录](solutions/openai-service-tier-billing-20261031.md#13-独立复审与同类问题修复)。

- 状态：功能已实现并完成本地定向验收、独立复审，纳入 `.syh.7`；[方案](solutions/api-key-group-budgets.md)及[实现验证记录](solutions/api-key-group-budgets-implementation.md)。
- 行为：五窗口同时限制 Key/Group；自然或滚动 7/30 天，手动重置默认保留周期，可选重启固定周期；到期与续期独立。组筛选立即生效，自助额度默认收起，无限额隐藏。
- 账目：数据库事务同时预占两层，最终实际费用原子结算，未知占用保留。视频任务独立保存原始价格及任务标识；日志清理和恢复不使其失联。旧档案附加配额保留。
- 升级与备份：Ent 新建四张独立预算表，未改已发布迁移；直接上游 b205ae8e 无同名 schema。备份 1.5 带策略、账目、占用、锚点、版本及审计；已有目标预算历史拒绝合并，未完成视频恢复需要对应渠道。
- 验证：七个相关 Go 包回归通过，前端七项定向测试通过；独立 6.1-sol max 收尾复审通过。真实管理页面及合成数据自助组件完成浏览器检查。全量 TypeScript 仍有 172 项存量错误；真实多数据库、压力与收费供应商未验证，详见记录。
- 追加复审：默认预算时区沿用系统且保存后固定；补自然月/年续期和月末/DST测试；仅固定的已选窗口可重启周期。混合项目/个人/服务账号Key共享组额度回归通过。
- 上游同步重点：新表与原子锁顺序、执行器外层预算包装、异常流/视频结算、GraphQL 权限与自助查询次数限制、备份版本和 UI 显隐不得丢失。

### API 密钥分组

- 2026-12-24（rc1-fork.52）分组固定额度由继承分组的密钥共享，优先使用周期余额。固定支出只计入分组总额和密钥自身的账目，重算分组周期用量时须扣除该部分。单独设为不限额的密钥仍记录费用，保留启停和有效期检查。同步时核对在途预占、结算与释放、并发调整、批量摘要和自助用量。参见[分组固定额度](zh/guides/self-usage.md#分组固定额度)。
- 以 `v1.0.0-rc1` 为上游基线，Ent 自动补充 `budget_charges.fixed_eligible`（默认 false）和 `budget_postings.fixed_amount`（默认 0）。旧账户默认继承分组、未设置固定额度。备份 1.9 保存余额、额度模式和可使用固定额度的预占，恢复时核对在途流水，兼容 1.8 及此前支持的版本。升级时同步更新所有读写额度的实例，避免旧实例写回缺失新字段的账户状态。
- 手动重置按周期版本保留在途请求的预占分配。迟到费用依赖重置记录和原版本的入账流水。同步时核对启用固定额度前的预占、连续重置、超预估结算、取消和释放后补账。自助用量页手动刷新会更新余额，定时刷新日志时额度单独轮询，避免触发密钥限流。

- 2026-11-24（随 fork.25 发布）新增按渠道设置分组及单密钥计费倍率、冻结执行价格、分组管理费用对照。同步时核对首次派发的分组归属、密钥费用配额、归档分项及备份跨归档恢复的去重，并保留自助视图的计费口径。参见[计费口径及示例](solutions/key-group-channel-rates-20261124.md)。
- 单密钥倍率弹窗按项目与密钥配置筛选渠道，渠道名称、标签和编号可搜索。同步时核对多个配置对同一渠道的去重、配置范围外的旧倍率保留，以及渠道管理页和倍率列表的编号一致。项目负责人仍须具备系统渠道读取权限才能查询，改价还须有系统渠道写入权限。验证保存等待期间无法改动草稿，离线或保存失败后可继续编辑。

- 本周期临时加额（rc1-fork.11）：只调整选中分组和周期的可用金额，保留常规上限、消费记录和在途占用。固定周期在原刷新点到期；滚动周期在发放时确认的下一笔释放点到期，不延期、不结转；无截止点及总额不支持。单项重置、移除限额会清除对应加额。同步上游时一并核对分组提交回执、预算准入、批量摘要及自助额度查询。
- 2026-11-18 复核：预约切换刷新规则会早于加额截止时，分组应在切换后再发放；滚动消费按 UTC 时刻查询，按预算时区展示。分组列表、详情和批量预算在同一次读取中核对占用与消费，避免结算时重复扣减。到期回读须涵盖因加额暂时退出「额度耗尽」筛选的分组。

- 阶段独立审查补修（2026-11-09，本地未发布）：成员快捷保存的回读检查覆盖包含目标密钥的批量额度查询，失败保留重读流程、不重复写入；整批 Key／共享 Group 额度与流水在同一只读快照内读取，避免结算时把旧预占与新费用同时计入。独立 `gpt-6.1-sol / max` 审查与主执行者复现、自检、局部类型和真实页面故障回读验收完成。没有改变结算或预占规则，无 schema 变化；见[独立审查记录](../.agent/summary/fork4-independent-review-20261109.md)。

- 永久删除密钥（已随 `.syh.15` 发布）：API 密钥页提供删除菜单，分组成员支持逐条及勾选批量删除；同一选择整体提交、失败整体回滚。凭据原文不可恢复，保留删除身份关联历史请求、用量、分组及额度账目，已受理请求继续结算，不退还历史消费；数据库更新保护阻止旧编辑／轮换操作写回已删除密钥。缓存仅在最终提交后失效，删除身份参与周期刷新；历史统计和备份恢复保持关联及删除状态。普通管理列表不展示删除项，权限、项目与个人密钥边界不变。无新增 schema/data migration；业务、GraphQL、备份定向测试及隔离 SQLite 浏览器联调通过，未验证多数据库实例和真实 Redis 多实例。主要实现为 `internal/server/biz/api_key_delete.go`、`internal/ent/schema/api_key.go`、历史统计与备份读取链，以及两处页面共用的 `delete-keys-dialog.tsx`。 按用户指定的 gpt-6.1-sol / max 独立审查与主执行者自检，补齐 API 页删空 cursor 页、密钥搜索导致分组顶层页失效的回退，同请求内重复历史身份读取去重，以及删除时仍加载已关闭配置弹窗详情导致的错误提示；新增定向用例、两项实际分页重放及配置详情按需加载验收通过，未扩大到共享分页或全页加载重构。

- 单项快捷编辑：名称／备注通过就地小表单保存，启停使用行内开关；额度支持设置、增加、取消单个周期限额，有效期支持快捷顺延、自选和永不过期。复用原管理接口的权限、版本检查及原请求恢复，批量预检和高级设置保留；不新增迁移。独立复审后补齐夏令时校验、可用金额下限、回读失败重试与在途切页恢复，定向测试和隔离接口故障注入通过，未发现剩余阻断；范围和限制见[快捷编辑验收](../output/implementation/axon-group-quick-edit-20261030/verification.md)。

- 2026-10-30 纳入 `.syh.7` 的增量：新增项目级独立分组管理页、备注／启停、共享额度汇总、展开成员，以及单条／批量创建、逐行清单、模板与独立额度、批量修改和移组。名称唯一范围改为项目＋分组，未分组单独查重；创建、改名、移组和删组检查目标冲突。OpenAPI 名称定位新增可选分组参数，歧义不会任取第一条。批量操作逐行提交，成功回执与业务数据同事务保存，断线恢复复用原批次；版本检查避免覆盖并发修改，停用分组不覆盖成员自身状态。
- 增量升级：Ent 托管分组 `note`／`enabled`／`revision` 及 `api_key_operations` 回执表，不新增 data migration 版本，不修改已发布迁移；沿用上述目标上游核对。SQLite 旧表升级、重复升级及同组／跨组并发测试通过。MySQL／PostgreSQL／TiDB 实例升级与并发未验证。
- 增量验收：业务、GraphQL、OpenAPI、数据库定向测试与四项前端数据处理测试通过，真实浏览器已验证批量创建、部分成功、单行覆盖、改名移组、批量字段保留、断线恢复及小屏操作。全量 TypeScript 有 172 项未改动区域的存量诊断，本轮文件无诊断。未运行 lint／build，未调用收费供应商，未执行真实凭据导出。实际截图和命令见[验收记录](../output/implementation/axon-group-management-20261030/verification.md)。
- 同日独立复审：按用户指定 gpt-6.1-sol / max 完成只读审查与修复复核，主执行者同步自检。补齐锁后名称／目标组当前读、备份 1.6 分组启停与空组、未知批次可收起与内存恢复、空白分组导入拒绝、额度版本与相关缓存刷新、移组候选账号隔离及预算操作账号隔离；备份全包、非绕过权限、SQLite 并发移组与四项前端测试通过，浏览器完成连续额度修改和恢复复验。未发现剩余阻断，复审结束时未提交，之后用户已明确授权提交；多数据库实例及既有全量类型错误限制保留。
- 再次限定复审：只追踪既有缺陷修复和直接影响，补齐混合列数／无明确目标导入的归属校验、旧入口移组候选缓存失效。独立复核闭环；本轮仅新增导入测试（1 用例、9 断言）及修改文件定向类型检查通过，复用其余既有验收证据，未启动服务或扩大审查范围。

- 状态：实现与定向复审完成，纳入 `.syh.7`。项目内可选分组、分组管理与默认筛选；请求及统计统一显示密钥与分组，无分组回退用户。使用者可凭组内有效 Key 查看整组用量，管理端用量统计和排行榜增加分组维度。
- 归属：仅密钥保存可空 `group_ref`，按当前关系汇总历史，移组不改写请求；无分组排除在分组统计外。分组查看与用量页使用 `read_api_keys`，分组编辑及归属修改使用目标项目的 `write_api_keys`，与 API 密钥页面绑定，不再额外要求 `write_users` / `write_roles`；特殊类型 Key 创建仍沿用 API 密钥的原有授权检查；自助端每次查询重新核实当前归属及项目。
- 代码：`internal/ent/schema/api_key_group.go`、`internal/server/biz/api_key_group*.go`、`api_key_labels.go`、`self_usage.go`、`consumption*.go`，对应 GraphQL、密钥页、请求展示和统计前端。备份 1.6 按项目及分组名称恢复关联，包含空组、备注和启停；恢复旧格式沿用原默认值，新格式由旧程序拒绝而非静默忽略分组停用。
- 升级：Ent 托管分组表、可空列和项目内唯一索引，不新增 data migration 版本。已核对直接上游 `v1.0.0-beta10-fork.7`／`b205ae8e` 无同名定义。SQLite 覆盖旧密钥保持无分组、重复升级、项目内唯一约束；MySQL／PostgreSQL 实例升级未验证。
- 验证：组员历史聚合、移组与缓存更新、自助项目隔离、管理权限、跨项目拒绝、删除清空成员、备份恢复及默认筛选存储均有回归测试。使用与取舍见[中文说明](zh/guides/self-usage.md)及[英文说明](en/guides/self-usage.md)。
- 独立复审：按用户指定的 gpt-6.1-sol / max 完成只读审查，主执行者同步自检；修正全站同名分组辨识、失效默认选项可见性、移组后的自助标签与非活动范围缓存，以及请求详情缓存刷新。后续定向复审补齐移组后仅切日志筛选的范围同步：汇总和日志按服务端返回的范围身份重新取数。新增回归和隔离页面复验通过，未扩大个人 Key 的原有所有权边界。
- 同步上游注意：核对分组表名、密钥可空字段、查询权限、统计连接与新缓存版本；不要引入同名跨项目合并或接受自助端任意分组编号。

### 渠道实时用量与复用会话配色

- 列对齐修复（2026-11-02，已随快照 7f592ffb 部署）整表按已加载数据的本地化数字长度统一分配当前值与上限区域，数字右对齐，未配置上限保留空位。中英文、缺数据及不同位数的浏览器布局样本通过，数据来源与刷新入口沿用现有逻辑。

- 2026-11-02（已随 .syh.12 发布）：渠道列表在健康状态与优先级之间增加「并发 / RPM」列，未限流渠道也显示当前用量，已配置的上限与当前值并列。队列、TPM 和等待超时集中放入该列的悬浮说明；隐藏该列时不查询对应实时字段。请求列表复用会话图标采用 CCH 的 violet 配色。
- 后端新增 `liveUsage`，复用请求的获取／释放生命周期统计并发，排队请求单独计数。RPM 为本实例当前自然分钟放行的上游尝试次数，含重试，整分钟及服务重启时归零；所有协议入口共享渠道计数与限流窗口。原 `liveLimiterStats` 返回契约保留，无数据库迁移。
- 验证覆盖不限流、流式结束、重复清理、修改限制后的在途请求、RPM 拒绝，以及本地 Chat Completions／Responses 合并计数和排队释放。同步上游时核对中间件顺序、跨协议共享计数和流关闭后释放逻辑。

### 客户端取消后的接续展示

- 本地回归修复（2026-11-09，未发布）：精准接受 `stream_delivery_canceled` 的交付取消诊断，允许其上游执行已完成，保留旧无诊断取消路径。超时、写失败、未确认交付、真实上游失败均不折叠；租户、轮次、紧邻和时间边界保持。新增 12 组状态／诊断组合验证主行、分页、状态计数及历史，原记录不改写；规则同步中英文 Codex 指南。
- 2026-11-08（已随 beta12-fork.3 发布并部署双机）：请求列表在分页前折叠有明确客户端轮次依据的取消接续，后一次请求作为主行；灰色“接续 N”沿用重试次数的文字层级，保持 145px ID 列和主行高度。原记录状态、用量、费用及详情保留，历史点击后每页读取 20 条，展开区独立滚动。
- 新增内部 `requests.continuation_key` 和对应查询索引，新增幂等 data migration `v1.0.0-beta12-fork.3`。已核对原始上游 beta12 无同名字段或迁移版本，并验证其位于 fork.2 与 beta13 之间。同步上游时重点检查请求创建、客户端轮次解析、最后执行的计时边界、原始详情权限、代表行筛选与状态计数。
- 维护契约见 [Codex 集成指南](zh/guides/codex-integration.md#客户端取消后的接续记录)及对应英文版本。独立复审修复并发回填漏补和逐行接续计数；SQLite 行为与升级回归、三种方言的 SQL 结构检查、真实本地接口／页面验收通过。发版前又用 PostgreSQL 只读合成记录验证代表行、计数与历史，修复了表达式参数误用问号占位符的问题；参数由方言感知的 Builder.Arg 生成。两台 PostgreSQL 实库升级及真实接续记录展开通过，MySQL 实库升级仍未验证；阶段证据见[接续聚合验收记录](../.agent/summary/continuation-implementation-20261108.md)，发布后结果见[本轮发布记录](../.agent/summary/release-beta12-fork3-20261108.md)。

### 后台请求接收与加载失败诊断

- 本阶段独立复审（2026-11-11，已随 rc1-fork.2 发布部署）：用户指定 `gpt-6.1-sol / max` 独立审查及主执行者自检后，补齐普通渠道编辑与密钥启停／删除的上游快照失效，先取消旧读取再失效；快照复用和无更新早退仅用于自动刷新，手动／保存后刷新读取最新状态。修复开启自动刷新时仍重放历史批次的遗漏入口，以及筛选候选首次加载误显示空结果。上游21项、分页缓存20项定向补验与5个修复源码类型检查通过，沿用未受影响验收；最终复审无剩余代码阻塞，生产传输待定位边界保持。
- 2026-11-11（已随 rc1-fork.2 发布部署）：管理 GraphQL 发送前生成关联编号，保留接收／执行／客户端读取超时分类及响应编号；同页读取通知合并，渠道／请求／模型／用量页提供保留旧数据的局部失败与重试。公共分页改用当前渲染路由参数，修复切页时旧页面误用新参数额外查询；渠道 10 秒、请求滚动列表 3 秒复用完整新鲜窗口，过期、写入失效和历史窗口仍重读首页，刷新时间不触发表格行重建。渠道自动上游刷新复用已读整批快照、跳过进行中的相同渠道及无更新结果的重读；请求筛选与统计分组选项按需读取，版本检查修正 Query v5 不执行查询 `onSuccess` 导致的检查时间缺失。无数据库迁移或代理改动；线上正文 0 字节传输故障尚未定因。验证与限制见[本轮记录](../.agent/summary/admin-read-performance-20261111.md)。
- 独立审查补修（2026-11-09，本地未发布）：按用户指定 `gpt-6.1-sol / max` 审查及主执行者自检，统一 multipart 接收超时和既有限额错误，变量校验与执行阶段据真实入口区分，并把后台响应写入期限与接收预算衔接。四项失败先复现后通过，真实 TCP、33 MiB 导入、流式超限和真实本地账号重试回读通过；复审无剩余阻塞。普通 multipart 语法错误仍沿用原解析器响应，不扩大到解析器替换、数据库或推理路径。
- 2026-11-09：修复后台 GraphQL 请求读取／解码失败时，事务扩展访问尚未创建的操作上下文而再次异常的问题。已解析的写操作仍沿用原事务和跳过条件，服务账号只读限制保持。
- 接收中断、超时、超限与无效请求使用明确错误码；接收与处理阶段记录字节数、耗时和请求编号，不回显正文、凭据或原始解码输入。前端账号／系统状态入口显示具体失败原因和可用的请求编号，保留手动重试、已有成功数据和身份／项目校验。
- 后台路由在应用代码中区分接收正文和执行查询的时间预算，阻塞读取使用连接截止时间终止。复用原正文／上传处理，不复制正文；查询计时从完整解析后开始，客户端取消保持。同步上游核对 `routes.go`、`request_timeout.go`、`transaction.go`、`request_diagnostics.go`、`tracer.go`、两处入口 guard 与前端错误分类。无 schema/data migration，不依赖 Nginx 变更。
- 定向 Go 回归覆盖接收错误、损坏 JSON、成功查询、事务回滚、服务账号权限和 33 MiB 文件导入；前端 20 项相关测试通过，本地浏览器完成失败提示和重试恢复。补充验证慢上传获得完整执行预算、停滞读取按期结束、执行超时与客户端取消；当前最终修改仅在本地，待统一安排发版。此前提前提交的快照任务已取消、未生成镜像，生产 Nginx 已按要求恢复；不将临时网络恢复称为代理链路根因已消除。

### 用量统计与消耗排行榜

[专题维护台账](fork-maintenance-consumption.md)记录各版本的费用归属、日汇总复用、补账、排行榜导出与验收结果。

### Gemini 连续历史的渠道复用

- `fork.39` 支持未带会话编号的 Gemini 生成请求按项目、调用 Key、模型和完整历史匹配前一轮，复用现有候选渠道选择。同步上游时核对流式和非流式回复、请求日志的未识别状态及上游实际缓存用量。[Gemini API](zh/api-reference/gemini-api.md)
- `fork.42` 修复输出上限变化导致的会话识别失败。同步上游时运行 `TestGeminiHistoryVariableOutputLimit`，确认增删或调整 `generationConfig.maxOutputTokens` 不影响连续历史匹配，其他生成参数仍参与比较，原请求体保持不变。

### 上游余额与按 Key 同步成本倍率

- `fork.39` 支持为 New API 渠道设置独立管理地址。同步上游时核对账号验证、Key 额度和分组倍率共用管理地址，旧配置沿用渠道地址。改址后还应验证，旧刷新晚到时，数据库和页面都保留新地址的余额。[渠道管理](zh/guides/channel-management.md)

- 2026-10-30 纳入 `.syh.7` 的增量（已合入 `release/v1.0.x`）：补齐 DeepSeek、Moonshot 官方钱包与兼容 Billing 查询。复用 Key 和代理，官方域名直接选路，保留多币种；Billing 区分钱包与归属未明的额度，周期未知不相减。无账号的 Key 认证来源首次成功查询自动建默认账号并仅关联该 Key，New API 授权流程保持。
- 此增量沿用 JSON 存储，无新增表或 data migration。GraphQL 追加账号多币种列表、自动创建标记及用量区间，保留已发布单余额字段；旧未知且不支持结果按查询版本重新检测一次，同步关闭状态保持。查询失败不改变模型调用可用性。
- 同工作树修复 New API 账号余额被 Key 归属／分组查询阻塞：保留用户手动关联，账号查询结果与倍率状态独立，认证失败保留旧余额并标注。Key 搜索发送完整密钥及 `p/size`，拒绝歧义结果；不按尾号猜测倍率。页面批量刷新仅作用于当前筛选后的可见分页，翻页按快照到期判断；原发布的全局目标查询 API 保留但页面不再调用。
- 代码位于 `internal/server/biz/upstream/wallets.go`、账号汇总／刷新、GraphQL 和渠道余额组件；说明见[渠道管理](zh/guides/channel-management.md#查询上游余额与跟随倍率)。本轮使用本地模拟接口验证真实管理 API 与页面；真实厂商账号尚未联调。用户已批准合并与工作树回收；实现提交 `7ddfdbe3`，与主线分组管理整合提交 `9dc1c358`，相关 Go 检查和 12 项前端测试通过。合并不代表发布或生产部署。

- 状态：2026-10-28 已随 [v1.0.0-beta10-fork.7.syh.4](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.4) 正式发布，当时设为最新版本。New API 和 Sub2API 自动识别；复用渠道地址、代理与 Key，已有渠道默认关闭同步。余额、Key 额度、账户共享关系与倍率分别展示，未知账户不相加、不按尾号猜测关联。
- 提交：`e30717fe` 实现上游余额、逐 Key 倍率及发布说明；`855fe99c` 修正发布规范检查，亦为 `.syh.4` tag 指向的最终源码。
- 账号与 Key：纳入 `.syh.5` 的扩展为一渠道多账号，同渠道约定同分组／套餐、同倍率；不同倍率拆到不同渠道。每个账号独立保存认证，每把 Key 保存备注和归属；New API 通过对应账号授权直接查询 Key，无调用记录也可识别，不能确认归属时保留待关联。Sub2API 手动指定归属，读取版本化 billing 接口的当前有效 Token 倍率及有效时段边界。此扩展纳入 `.syh.5` 发布，不改变 `.syh.4` 产物。
- 余额与凭据：主列汇总账户余额、显示实际 Key 数，同账号去重、不同币种不相加；失败或过期标记部分汇总，停用 Key 不删除账户资金。Key 额度独立展示。完整 Key 和 New API 令牌只能通过渠道管理权限的独立读取入口主动显示／复制，不写入普通上游状态 DTO；替换令牌为显式操作。缺少认证或关联不阻止模型调用。
- Key 调度：`.syh.6` 纳入提交 `7ef215f1` 的 Key 优先级与唯一 Key 自动关联增量。每把 Key 保存整数优先级，默认 0、数值越小越优先；点击数字直接编辑。先选启用 Key 中最小优先级，再在同级内按会话复用开关复用或随机，不按倍率自动排序。修改备注或账号归属保留优先级。独立启停继续受至少保留一把启用 Key 约束，已发请求不中断。
- 单 Key 账号：New API、Sub2API 创建账号时，渠道只有一把且尚未关联账号的 Key 会自动关联，不覆盖已有归属。Sub2API 无账号、无旧认证且只有一把 Key 时，成功识别并查询余额或倍率后自动建立默认账号；同步快照使用更新后的配置指纹。多 Key 不推断共同归属。
- 上述增量沿用 JSON 字段，无新增 schema/data migration 或正式 fixture；`channel_accounts_test.go`、`channel_apikey_test.go` 覆盖优先级选 Key、备注更新、唯一 Key 自动关联、默认账号重复刷新与余额倍率回读。
- 同步：进入页面和切页检查到期缓存；单渠道、单 Key 可强制刷新；刷新全部覆盖各分页，跳过关闭项和完全不支持的渠道。已启用跟随渠道复用现有调度器每分钟检查是否到期。暂时错误按配置间隔重试，认证／不支持停止自动请求。关闭同步切回手动；查询失败不参与已有渠道可用性门禁。
- 成本：每次实际发送前按选中 Key 保存价格版本、价格计算时点、倍率和来源；流式响应、普通响应、持久用量及历史展示共用记录。重试重新捕获，旧执行不因配置变化重算；手动保存优先，超过 30 分钟或时段边界使用备用并标为估算。固定费用保留手动。成本排序按生效倍率，多 Key 取最小值。
- 界面：88px 普通行、两行模型摘要、悬浮完整列表和点击现有编辑窗口；创建时间默认隐藏；数字快捷编辑直接聚焦和选中。详细使用方法见[渠道配置](zh/guides/channel-management.md#查询上游余额与跟随倍率)与[成本追踪](zh/guides/cost-tracking.md#按-key-固定成本倍率)。
- 刷新边界：刷新 mutation 限定单渠道、单 Key；页面统一逐 Key 执行、跨渠道最多三路。查询和账号验证不进入 GraphQL 外层事务，快照独立保存；查询总预算最多 24 秒并按父请求截止时间预留 2 秒保存，锁等待可取消。刷新取消旧缓存读取后发布并回读，重新查询倍率排序；保存预览同时检查上游观测时间与本地同步时间。回归用例覆盖正常 GraphQL 入口的超时隔离、无长事务、锁取消、前端并发边界与旧读取竞态。
- Schema：`channel_upstream_statuses`、渠道敏感账号字段及执行／用量成本快照字段由 Ent 托管。多账号沿用 JSON 字段，新增 data migration `v1.0.0-beta10-fork.7.syh.5`，保留旧账号令牌，只关联有匹配配置快照且能证明账户身份的 Key；重复执行幂等。已对照直接上游 `b205ae8e`（`v1.0.0-beta10-fork.7`），并验证 `.syh.4 < .syh.5 < fork.8`。已有唯一索引为渠道整数 ID 与 64 字符哈希，不索引 JSON。旧渠道保持关闭。备份保留账号、备注、归属、地址与历史成本快照，查询缓存不备份；旧备份认证恢复为独立账号并保留待关联。
- 代码：`internal/server/biz/upstream/`、`channel_upstream*.go`、`channel_accounts.go`、`channel_apikey_provider.go`、`request_cost_snapshot.go`、`channel_routing_query.go`、`usage_log.go`、GraphQL `channel_upstream.graphql`／`channel_accounts.graphql` 和渠道前端 `data/channel-{upstream,accounts}.ts`、`components/channel-accounts-panel.tsx`、`channel-credential-actions.tsx`、`channels-api-key-management-dialog.tsx`。纯数据定义位于 `schema.ts`，不依赖 React 查询 Hook。
- 验证：新增本地 HTTP 用例覆盖两种协议、零值倍率、账号 ID 自动识别、当前分组、账号不匹配、无调用记录、独立查询失败与旧版接口；业务用例覆盖关闭不请求、未到期缓存、手动优先、地址变化失效、按 Key 固定成本、跨执行保持价格；SQLite 覆盖旧 schema 升级及重复迁移，备份用例覆盖敏感字段不从普通 JSON 泄露和持久快照。MySQL／PostgreSQL 实例升级与真实上游账号尚未联调。
- 发布检查：最终源码 `855fe99c` 的 [Test](https://github.com/Syh1906/axon-hub/actions/runs/40619414824)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/40619414684)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/40619414659) 全部通过；前端 115 项单元测试、发布脚本 3 项及 Windows 版本比较 6 项通过。TypeScript 检查仍有 172 项既有诊断，未报告为通过；未运行本地 lint/build。真实账号、完整页面保存／刷新流程、存量跨方言升级和生产恢复仍未验证，不以 CI 成功替代这些验收。
- 同步上游注意：核对新增表／字段与账号凭据敏感性、逐 Key 独立刷新及事务边界、实际请求选 Key 后捕获成本和重试重新捕获；保留历史快照与备份字段。无新增持久测试 fixture，临时发布脚本夹具已清理。升级前备份；旧版不理解新增同步与成本快照，回退须评估新结构及备份后的数据，不能直接删表或自动回滚数据库。

### 渠道多个上游地址与接口路径

- 已随 `.syh.14` 发布的修正：地址失败判定统一提取原始 HTTP 与转换后错误的状态，避免流式 524 在原地址空转；转换后的 429 同样跳过同渠道重试。HTTP 413 与已证实的图片中转容量 400 跳过重复同渠道／换模型，保留既有跨渠道与加密续聊限制。最终错误区分上游响应超时和网关整次期限耗尽，首次保存失败时即补分类；保留上游错误字段，不将本地 504 伪记为上游状态。未增加重试／超时预算或输出后重放。实现：`channel_addresses.go`、`outbound.go`、`request_failure.go`、`request_execution.go`、`orchestrator.go`；回归覆盖转换后状态、真实流式管线、固定 Key、容量切换、超时输出与日志。

- 状态：纳入 `v1.0.0-beta10-fork.7.syh.5` 发布。创建／编辑表单增加地址侧面板，支持名称、地址、启停、优先级和单个／全部测速；统一保存、取消丢弃草稿。原端点配置改为「接口与路径」，合并默认与自定义配置，显示最终请求 URL，保留按模型指定接口。
- 请求：按启用地址的优先级升序选择；连接错误、响应超时和 5xx 可切换地址，固定模型与本次选中的 Key。复用现有同渠道重试次数与请求截止时间，401／403／429 不切地址，已提交流式内容不重放；接口专用地址不被渠道列表覆盖。账户同步仍使用渠道 Base URL。
- 升级与存储：地址保存在 `ChannelSettings` JSON 内，无新表或列；与账号扩展共用 `.syh.5` 数据迁移，将普通旧单地址变为首条地址。测速只发送连通探针、不生成模型输出，不自动改变优先级。
- 代码：`internal/server/biz/channel_addresses.go`、`internal/server/orchestrator/channel_addresses.go`、`outbound.go`、`llm/pipeline/pipeline.go`、`frontend/src/features/channels/components/channel-{addresses,endpoint}-editor.tsx`、`data/channel-addresses.ts`。
- 验证：业务与请求测试覆盖地址顺序、停用过滤、认证错误不切换、请求内容与 Key 保持、超时与重试次数；前端用例覆盖版本补全、显式路径和默认接口合并。真实上游故障切换与 MySQL／PostgreSQL 实例升级仍待联调。
- 同步上游注意：核对请求转换、认证选择、同渠道重试及流式提交边界；不能通过独立重试循环叠加次数。保留专用接口地址和供应商固定地址约束。

### 渠道同名与稳定关联

- 状态：2026-11-10，纳入 beta12-fork.5。渠道创建、改名、复制、批量创建和导入允许同名；复用既有 ID，标签变化不改变历史归属。取消排重查询和自动编号。
- 审查修复（2026-11-10，纳入 beta12-fork.5）：密钥配置、模板新建／编辑、项目配置、模型排除渠道改为共用 `ChannelMultiSelect`，直接传递 ID，取消名称反查。重复名称选项附带标签、服务商和 ID；普通模型关联、批量关联与渠道优先级同步区分同名项。五个真实页面保存后的数据库回读均为 `[2,3]`，没有误写为 `[1,3]`；标签搜索、键盘选择和独立移除通过，新增及相关前端用例共 35 项通过。
- 用量恢复修复：`internal/server/backup/restore_usage.go` 按已映射的请求、项目、渠道及账目身份和数量匹配，先保留内容一致的记录，再匹配后续结算更新；不再按请求 ID 丢弃第二笔账目。覆盖请求与用量共同恢复、仅用量恢复、同／跨渠道、多笔相同账目跨批、重复恢复和缺项补齐；备份定向用例 49 项通过（含子用例，SQLite）。旧上游账号测试同步验证 1.7 默认新建及显式目标覆盖契约。本次无 schema、迁移或备份格式变更。
- 渠道配置支持拖动标签调整展示顺序。渠道列表和消耗排行榜按保存顺序显示前两个标签，展开后沿用同一顺序。排行榜仅在同名渠道下显示标签和服务商，保留 280px 渠道列和 64px 行高。搜索过滤后保留同名状态，服务商搜索同时匹配原始键与当前语言显示名。当前元信息一次批量读取并附加到统计结果副本，避免修改共享缓存。渠道编辑仅刷新渠道维度，仪表盘按 ID 对应费用。
- 备份格式升级到 1.7，增加无凭据渠道索引、价格来源 ID 和显式目标选择；新渠道保留实际分配的 ID 对应关系，价格、用量、模型绑定、密钥渠道优先级与待结算任务共用映射。旧格式仍支持唯一名称匹配；旧纯价格备份从价格条目提取名称来源并支持显式目标。缺少实际渠道配置的部分备份不能新建，服务端拒绝无法兑现的映射；仅恢复部分内容不被未使用的同名渠道阻塞。
- Schema：Ent 将 `channels_by_name` 改为普通索引，无新 data migration；生成 `internal/ent/migrate/schema.go`。已有 ID 不变；产生同名数据后不能直接回退旧唯一索引版本。同步上游需核对其名称约束、导入和备份格式。
- 主要路径：`internal/ent/schema/channel.go`、`internal/server/biz/channel*.go`、`internal/server/biz/consumption_channel_identity.go`、`internal/server/backup/channel_identity.go`、`internal/server/backup/restore.go`、`frontend/src/features/consumption/`、`frontend/src/features/system/components/restore-channel-mapping.tsx`。使用说明见[渠道配置指南](zh/guides/channel-management.md#同名渠道与标签)。
- 验证：定向用例覆盖同名生命周期、SQLite 旧索引升级、缓存快照隔离与单次元信息查询、备份往返及部分恢复的歧义处理；真实本地页面验证普通单行、同名副行、搜索、模型展开和恢复目标选择。PostgreSQL／MySQL 实例升级未验证（本机 Docker 引擎未运行）。

### 标签优先级、渠道快捷设置与表单增强

- 并发设置保存补充（2026-11-10，纳入 beta12-fork.5）：定向测试发现同一时钟刻度可能让两次保存复用 `updated_at` 版本。受版本保护的写入现在至少推进 1 毫秒，保证后续旧快照失败并重新合并，避免并发设置互相覆盖。局部修改 `ChannelService.UpdateChannel`，无 schema/data migration；固定时钟回归、旧版本拒绝和四个字段并发保存连续 5 轮通过。

- 2026-11-07 渠道表头修复（已随 beta12-fork.1 发布）：共享 `DataTableColumnHeader` 的 `fitContent` 仅在渠道列启用，减少排序按钮重复间距并完整显示短标题；其他页面默认行为保留。真实页面确认状态／优先级／权重完整且排序入口可用；无接口或数据库变化。

- 版本：标签默认优先级首次纳入 `.syh.3`，默认标签与列表交互纳入 `.syh.5`；全局与全部标签统一编辑纳入 `.syh.6`，实现提交 `b78f041f`。全局和标签值保存于 `ChannelSettings` JSON，无新增 schema/data migration；旧 JSON 缺省保持原调度行为。
- 保存与校验：渠道优先级浮窗同时编辑全局值和全部标签值，列表筛选不锁定编辑范围。全局与标签原子保存，普通渠道编辑保留此值；标签留空使用全局，全局留空沿用模型关联。允许 -2147483648～2147483647 的整数，包含负数和 0；未完成数字由原生表单校验阻止，保存接口拒绝越界。保存后等待列表回读再结束，避免慢网连续编辑使用旧草稿。

- `.syh.5` 增量：默认标签支持空／单／多选（任一匹配），浏览器保存；摘要解析匹配 ID 后服务器分页。单标签优先级保留，多标签沿用渠道自身最小值。渠道与模型行取消悬浮缩放；无迁移。代码新增 `channels-default-tags.tsx`、`utils/default-tags.ts`；`default-tags.test.mjs` 与原优先级测试覆盖偏好读写和既有语义。
- `.syh.7` 增量：渠道页增加“默认服务商”，沿用默认标签的浏览器偏好形式，单选服务商分组（图片分组独立），保存后立即应用并重置分页，重新进入时恢复并显示对应分组；与默认标签共同筛选。清空恢复全部，临时切换和取消不改写默认值。首次统计加载及所选分组无渠道时仍按服务商类型筛选，不扩大为全部；选中分组始终保留在可见页签内。无后端接口或数据库迁移；`default-provider.test.mjs` 覆盖偏好回读、清空、非法值、协议归组及存储失败。

- 渠道筛选交互（2026-11-10，纳入 beta12-fork.5）：标签、模型、状态点击名称只选该项，点击方框追加／移除；有选中项时，“清除筛选”固定在下拉框底部，不随候选列表滚动，搜索无结果仍可清除。供应商入口保持原行为。模型新增 `QueryChannelInput.models`，按任一模型匹配并沿用别名／前缀规则，普通排序及优先级／倍率排序均先过滤后分页；已发布的 `model` 单值条件保留，两者同时传入时取交集。无数据库迁移。定向后端用例覆盖多选、别名、去重、分页、零匹配及单值条件组合，隔离浏览器验证选择、键盘和底部清除交互。
- 筛选复审：新模式的方框隔离列表键盘导航，保留 Space 切换与 Tab／Escape；共享组件的原有调用方保留原搜索语义。`internal/server/gql/channel_query_test.go` 覆盖真实 GraphQL 请求到结果回读，独立审查发现的两项问题已修正并定向复验。
- 完整页联调修正：SQLite 的模型列表／配置 JSON 以 TEXT 保存时，普通排序的模型候选通用扫描会发生类型断言异常并卡在关闭结果集，表现为筛选请求超时。改为与调度排序一致的实体读取，仍只投影 ID、模型和配置三个字段；`channel_query_test.go` 混用 TEXT／BLOB 覆盖该失败路径，无数据库迁移。
- 契约：密钥显式覆盖 → 请求命中标签的最小已配置值 → 渠道全局值 → 模型关联；密钥标签优先于项目，排除型标签不提供标签默认值，无标签请求也使用全局值。先完成原权限与模型过滤，覆盖不能添加候选。
- 排序：所有负载均衡策略在同优先级内按权重分层，同权重再评分；保留硬不可用、近期失败、熔断恢复和轮询健康退避以及会话复用。此更新取代下方旧记录中的“四种策略行为不变”和跨权重比例分流；同步上游时须核对比较器与健康评分。
- 界面：标签批量编辑优先级及权重；标签默认可见，列表直接点击三列数值；无单标签筛选时优先级展示全局值，未设置全局值的旧渠道保留自身标签最小值展示。优先级／倍率按全筛选结果排序后分页，默认展示排序保存在浏览器。倍率专用 mutation 保留成本项、历史版本及事务锁。
- 模型表单：右侧从目录导入整张模型卡片（能力、模态、价格、限制和日期），不改左侧标识／规则；左侧仅空价自动填充，含零价配置及切换开发者均保留已填价格。姓选填且清空可保存；渠道从管理模型列表多选具体 ID，按手动模型保存，不自动关联。
- 代码：`internal/server/biz/channel_routing{,_query}.go`、`channel_price.go`、`internal/server/orchestrator/candidates_priority.go`、`load_balancer.go`、`frontend/src/features/channels/components/channel-routing-value-cell.tsx`、`channels-tag-priorities-dialog.tsx`、`channels-model-picker.tsx`、`frontend/src/features/models/components/models-catalog-import.tsx`。渠道大表单按 hook／纯函数／渲染拆分，手写文件均低于 2200 行。
- 验证：`channel_routing_test.go` 覆盖事务整体回滚、普通编辑保留标签设置、倍率保留原价格以及含零值／继承项的跨页排序；`candidates_tag_priority_test.go` 覆盖标签与密钥继承、权限集合不扩张和权重。相关四个后端包全部测试通过；前端价格用例和浏览器验证覆盖导入、零价保护、空姓回读及筛选多选。没有真实供应商调用，无新增持久测试 fixture。
- 维护注意：JSON 值排序沿用筛选后内存分页方式，会读取全部匹配渠道；非常大规模渠道列表需另行评估数据库表达式排序。启用渠道使用现有提交后刷新与 live 更新；无跨版本共享的渠道序列化缓存结构变更。


### 模型入口校验与渠道分发

- Gemini 生图模型发现（fork.49）。开启「列表中隐藏不可路由模型」时，缺少专用图片接口的渠道仍可通过首选的 `gemini/contents` 接口提供生图模型。同步上游时核对[密钥的可见范围](../internal/server/api/openai_retrieve_test.go)、[停用接口与模型指定协议](../internal/server/biz/model_routability_test.go)和[混合渠道的原有生图、编辑请求去向](../internal/server/orchestrator/select_endpoints_test.go)。

- 豆包 Seedance 标准视频任务：创建结果未确认时禁止重放，按供应商终态处理项目记录与预算，按限时 URL 下载成品。同步上游时检查同渠道及跨渠道重试、创建已发出后的总时限、迟到查询覆盖终态、取消与删除的竞态、409、用量和错误显示策略。[Issue #10](https://github.com/Syh1906/axon-hub/issues/10) ｜ [调用说明](zh/api-reference/openai-api.md#豆包-seedance-视频任务) ｜ [接口回归](../internal/server/seedance_video_test.go)

- Gemini 显式缓存（待发布）：CodeGateway 专用 Key 创建、列出、读取、续期和删除自己的缓存。普通与流式生成引用固定到创建时的渠道、原生端点、模型与供应商凭据，客户存储费由 sub2api 结算。Ent 新增 `gemini_caches` 表保存归属、有效期和元数据，已有业务数据无需转换。同步上游时核对双渠道、多凭据、跨身份拒绝、失效后的路由和缓存用量。续期结果未确认时，按已确认的有效期限制读取与生成，`retain_until` 保留原 Key 删除缓存所需的归属。下游恢复记录由 [sub2api #1](https://github.com/Syh1906/sub2api/issues/1) 跟踪。[Issue #9](https://github.com/Syh1906/axon-hub/issues/9) · [配置与 API](zh/api-reference/gemini-api.md#codegateway-显式缓存) · [供应商适配](../internal/server/api/gemini_cache_provider.go) · [隔离联调测试](../internal/server/gemini_cache_test.go)

- 查询与加载（未发布）：渠道按模型筛选遵守 first/last/after/before，保留别名和隐藏规则；调用方遍历 pageInfo，无分页参数仍返回完整匹配结果。同次只读 GraphQL 操作共享模型关联渠道所需字段，不加载凭据。模型全量分组数据分批取回并可取消，游乐场候选仅取 ID／名称；候选缓存离开页面／弹窗后回收。保留完整候选和全局排序，不截断结果。实现为 `channel_query.go`、`model_query_cache.go` 与前端模型查询钩子；无 schema 变更，10001 条完整候选和 SQL 查询次数证据见[追加验收](../.agent/summary/request-followup-verification-20261101.md)。

- 行为：正式请求在 API Key 模型映射后，必须解析到已注册且启用的模型，再按开发者与
  模型的有效关联选择渠道；模型不存在、禁用、归档或无可用关联时拒绝，不回退直连渠道。
- 规则入口：模型配置支持精确、字面前缀、字面后缀、正则；启用精确配置优先，其他规则按
  `match_priority`、ID 升序取首个匹配。请求与公开目录（含 Codex）仅在关联目标渠道全部被项目或 Key 范围排除时跳过该配置；两条均可见时精确优先，无关联、范围内渠道停用或缺型号不改走正则。选中后才判断公开 ID 或请求条件，不改变同渠道版本排序。创建／编辑内的匹配测试与选路共用后端匹配器，测试不发上游请求。
- 创建交互：默认只创建并返回列表；“创建并关联”保留在创建方式菜单。菜单沿用外层 Dialog
  的页面交互限制，避免创建完成并关闭弹窗后残留鼠标禁用状态；打开创建／编辑表单时先聚焦标题。
- 公开 ID：`public_model_ids` 可为零／一／多个符合规则的具体 ID；显式空数组隐藏发现但不禁用调用。
  旧精确模型的 null 沿用原 ID；规则 null 不公开。三种协议的列表和详情按实际胜出配置与密钥范围展开，
  不泄露表达式或隐藏 ID，不因低优先级规则公开同名 ID 而改变胜出配置的可见性。
- Gemini 目录（已随 fork.16 发布，`289a243f`）：原生路径和 `/v1beta` 均按列表返回的名称读取同一目录项。两个测试密钥的可见范围不同，隐藏和不存在的模型都返回 404，读取目录时本地模拟供应商收到零次调用。无需数据库结构或数据迁移。[Issue #8](https://github.com/Syh1906/axon-hub/issues/8) · [Gemini 接口](../internal/server/api/gemini.go) · [联调测试](../internal/server/codegateway_integration_test.go)
- 开发者身份：内置 ID 在单个／批量创建、编辑与开发者规则保存时统一大小写；列表分组、规则编辑、实际继承及决策计数使用相同身份。已有大小写规则条目全部保留参与继承，自定义名称不转小写。无数据库迁移；`model_developer_test.go`、`candidates_model_rules_test.go` 和前端 `developer.test.mjs` 覆盖写入、旧值继承及输入识别。
- 列表匹配类型：模型 ID 旁使用现有 `matchType` 与翻译显示精确／前缀／后缀／正则，保持单行。
- 批量关联审查修正：新增优先级统一原编辑 0–10；同渠道预览合并模型；追加前回读覆盖后端允许的三层条件组叶节点。多标签零匹配禁发空 ID 查询，摘要与标签目录归入渠道缓存失效范围。无新增迁移。
- 批量关联：`.syh.6` 纳入 `7ef215f1` 的类型与预览完善。列表多模型支持与单模型一致的七种类型：渠道内沿用请求模型、渠道内精准／正则、标签精准／正则、全局精准／正则。固定模型可按目标渠道列表下拉选择或输入；正则预览使用后端匹配器；沿用请求模型保存动态规则，不固定预览模型名。相同预览合并请求。单模型弹窗支持批量选择渠道模型；追加去重、保留原设置、逐项结果与失败重试，移除前端 10 条限制。代码为 `models-bulk-association-dialog.tsx`、`association-bulk-picker.tsx`、`utils/bulk-associations.ts`；`bulk-associations.test.mjs` 覆盖重复、条件／停用规则及 30 条追加。无 schema/data migration。
- 关联：新增 `channel_request` 沿用本次 API Key 映射后的 ID，不要求渠道目录预列此 ID；固定模型关联保留。
  规则继承开发者配置也使用具体请求 ID；规则及动态关联逐请求解析，避免共享缓存串用不同请求 ID。
- 映射与列表：API Key 映射采用首个匹配、不递归映射；公开模型列表只下发启用的注册
  目标及有效别名，不再合并渠道独有模型。OpenAI 模型详情使用映射目标元数据，保留对外别名。
- 设置：删除渠道回退、渠道模型列表合并及对应黑名单设置；旧 JSON 键被忽略，不能恢复旁路。
- 管理边界：Playground 指定渠道要求系统级 `write_channels`，项目所有者权限不能代替；显式查询渠道模型要求
  `read_channels`。已创建视频任务的查询、删除仍使用任务记录中的渠道，不重新选择推理模型。
- 同步上游注意：保留注册准入及映射目标校验，不能恢复按渠道支持模型直接选路；升级前
  核对未注册的渠道模型及映射目标，先补齐所需模型与关联，不自动注册或放宽准入。
- 提交：`569152cc`（`feat(models): 强制注册模型准入并按关联分发渠道`）。
- 代码：`internal/server/orchestrator/candidates.go`、`internal/server/orchestrator/model_mapper.go`、
  `internal/objects/apikey.go`、`internal/server/biz/model.go`、`internal/server/api/`、
  `internal/server/gql/model.resolvers.go`、`internal/server/gql/system.graphql`、
  `frontend/src/features/models/components/models-settings-dialog.tsx`、
  `frontend/src/features/models/components/models-action-dialog.tsx`。
- 迁移：Ent schema 新增 `match_type`（默认 exact）、`match_priority`（默认 100）、`public_model_ids`（可空）；
  唯一索引改为 `(model_id, match_type, deleted_at)`。已对照直接上游 `v1.0.0-beta10-fork.7`
  对应提交 `b205ae8` 的模型 schema；沿用启动时自动 schema 迁移替换索引，无新增 data migration 版本，
  不修改已发布迁移。SQLite 升级测试覆盖旧索引存在／缺失、旧行默认值、公开行为、唯一索引和软删除后身份复用；
  MySQL/PostgreSQL 实库升级尚未执行。
  静态关联缓存键包含匹配类型；新规则不使用共享关联缓存。
- 测试与 fixture：`internal/server/orchestrator/model_admission_test.go`、候选渠道测试、
  `internal/server/biz/model_test.go`、`internal/server/biz/model_list_routability_test.go`、
  `internal/server/api/openai_retrieve_test.go`、`internal/server/api/chat_test.go`、
  `internal/server/gql/model_resolvers_test.go`、`internal/objects/apikey_test.go`，
  覆盖模型状态、关联限制、映射、Responses 续接和管理权限边界；无新增 fixture。
- 新增验证：`internal/objects/model_match_test.go`、`internal/server/biz/model_routing{,_upgrade}_test.go`、
  `internal/server/orchestrator/candidates_model_rules_test.go`、`internal/server/api/model_rules_test.go`，
  覆盖四种匹配、重叠胜出、隐藏／多公开 ID、别名权限、动态与继承关联、三协议列表及升级路径。
- 创建交互验证：本地浏览器验证默认创建、可选创建并关联、关闭后连续操作，以及长表单打开时
  保持顶部且不自动展开候选列表。

### 密钥渠道优先级与渠道请求设置

- 内置生图权限（2026-11-05，已随 `.syh.18` 发布）：请求设置新增独立 `allowImageGenerationTool` 开关，缺省／空值按允许处理。带 `image_generation` 工具的请求在项目和 Key 权限过滤后、负载均衡前排除显式关闭的渠道，不删除工具、不扩大权限；全部候选关闭时返回 HTTP 503／`image_generation_tool_not_allowed` 并记录选路失败。独立图片接口和无此工具的请求不受影响。复用 settings JSON，无数据库迁移。实现见 `candidates_image_tool.go`；回归覆盖默认值、备用渠道、权限范围、工具保留、无上游尝试及保存回读。维护时同步 GraphQL 输入／输出、所有渠道设置查询及前端设置合并函数。

- 行为：`APIKeyProfile.channelPriorities` 只覆盖已经过项目和密钥渠道／标签过滤的候选；数值越小越优先，
  无覆盖时先继承请求标签默认值，再继承模型关联优先级。同渠道同有效优先级合并并去重实际模型，同时保留每个模型的协议，
  避免重复计权或重试时沿用另一模型的协议；不修改全局渠道权重。
  同级权重分层、同权重负载均衡及既有会话粘性继续生效，不新增用户分组实体。
- 模板与缓存：优先级参加完整 profile 的深拷贝、比较、保存、模板导入导出与发布同步；直接修改仍脱离模板。
  API Key 序列化缓存键升为 `api_key:v2:`，避免旧缓存遗漏新增字段；启用渠道缓存为进程内对象，不跨版本反序列化。
- 渠道设置：`streamFirstEventTimeoutSeconds`、`nonStreamResponseTimeoutSeconds` 可空继承、0 取消该项渠道限制、
  正整数按秒生效；每次选中渠道后读取，即使禁用重试也应用显式渠道值，外层请求 deadline 继续约束。
  `disableSessionReuse` 同时否决普通粘性与健康门控 owner 绑定／复用，不影响正常候选或 Responses 上下文恢复。
  旧 owner 关闭复用后，后续成功的正常渠道可接管，决策原因记为 `session_reuse_disabled`。
- 界面：现有密钥配置与模板复用 `channel-priority-editor.tsx`；渠道行菜单新增独立“请求设置”，不重排渠道编辑页。
  渠道查询的静态字段选择归入 `data/channel-query-fields.ts`，原查询构造和导出接口不变，避免继续扩大已超长的数据文件。
- 迁移：复用既有 profile/settings JSON，新字段零值保持旧行为，无新 schema 或 data migration。
- 代码：`internal/server/orchestrator/candidates_priority.go`、`channel_request_settings.go`、
  `health_gate_selector.go`、`health_gate_session.go`、`llm/pipeline/pipeline.go`、
  `frontend/src/features/apikeys/components/channel-priority-editor.tsx`、
  `frontend/src/features/channels/components/channels-request-settings-dialog.tsx`。
- 验证：`internal/server/orchestrator/channel_request_settings_test.go`、`channel_response_timeouts_test.go`、
  `internal/server/biz/api_key_profile_template_test.go`，覆盖密钥并发隔离、重复候选合并、模板同步／脱离、
  每次尝试超时、0 与外层 deadline、普通粘性及健康门控归属；协议合并回归覆盖第二模型重试和健康门控裁剪。
  未向真实供应商发送验收请求。
- 同步上游注意：保留范围过滤先于优先级覆盖、每次尝试读取超时、两条会话复用途径同时否决的契约。
- 局部顺带修复：完整测试复现同渠道快速重建归属时 `time.Now()` 相同，旧请求可能误认新归属；
  新归属 generation 必须晚于缓存保留的旧标识，续租仍保持原标识。原晚完成回归用例加入时钟回退场景，
  避免依赖平台时钟粒度；不改变会话缓存形状或多实例串行化边界。

### 健康门控路由策略

- 状态：已实现。相关提交：`6298a0cb`、`328cb528`、`dd5e17d3`。会话归属与决策记录见
  「健康门控会话归属迟滞与决策记录」。
- 动机：管理端无法直观看到哪个渠道×模型坏了。现有 `(渠道, 模型)` 熔断器只挂在
  `circuit-breaker` 策略下，阈值写死，查询与重置方法无调用方
  （`internal/server/biz/model_circuit_breaker.go:144-149,359-435`）；默认 `adaptive`
  只按渠道扣分并在 5 分钟内衰减，坏渠道仍留在候选中，一个模型失败也会拖累同渠道其他
  模型（`internal/server/orchestrator/lb_strategy_bp.go:49-90`）；粘性渠道不经健康评分
  （`internal/server/orchestrator/candidates.go:709-721`），已坏的粘性渠道每个请求都会先
  失败一次再转移（粘性候选本身不做同渠道重试，`internal/server/orchestrator/outbound.go:694-699`）。
- 参考：CCH（`ding113/claude-code-hub` v0.9.5）的失败口径、全部不可用返回及管理端
  徽章/筛选/重置；不采用其按供应商整体熔断的粒度。
- 业务场景（用户确认）：
  - 长期红：某渠道×模型持续失败，不应频繁成为候选。
  - 间歇红：偶发失败、长期黄绿，本次请求需要绕开，下次仍可使用。
  - 单个渠道×模型损坏时，同渠道其他模型不受影响。
- 已确认决策：
  - D1 新增第五种负载均衡策略 `health-gated`（健康门控），与上游 `adaptive`、`failover`、
    `circuit-breaker`、`round-robin` 平行，可在系统重试策略、API Key profile 与模型设置
    中选择。上游四种策略的行为不变，以降低同步上游的冲突面。
  - D2 粒度：熔断主体为 `(渠道, 上游实际模型)`，即经渠道模型映射后发往上游的模型
    （候选项 `ActualModel`），不是请求模型或别名。
  - D3 全部候选熔断：选熔断最早到期的一个试一次；该次为计数失败或试探名额被占时返回 503，
    错误体为通用的服务不可用文案，不暴露渠道名（沿用 CCH，
    `src/app/v1/_lib/proxy/forwarder.ts:3214-3216,8626`）；结果为「不计入」类（如 400/404/422、429）
    时原样返回上游错误，不改写为 503。
    503 仅适用于尚未向客户端提交响应的失败；流式响应头已发出后
    （`internal/server/api/chat.go:190-197`）发生的中断沿用现有流内错误与终止语义，不重试、
    不改写 HTTP 状态码，健康结果按 R4、R6 记录；客户端取消后不再写响应。
  - D4 单机部署：健康状态只存进程内存，不做跨实例共享，重启后清零。
  - D5 统计范围：只统计走 `health-gated` 策略的流量；其他策略的请求不产生、不改变
    健康状态，保证管理端看到的熔断即实际生效的熔断。
  - D6 健康候选排序：模型关联优先级分组保持小值先；组内硬不可用
    候选后置，可用候选按渠道 OrderingWeight 大值先。WeightRoundRobin、LatencyAware、
    RateLimitAware、QuotaAware 综合分仅在同权重内排序，避免旧渠道历史样本压过新增高权重渠道。
  - D7 现有 `circuit-breaker` 策略及其熔断器保留原样，不改动、不复用其实例。
- 健康状态规则：
  - R1 状态：健康、不稳、熔断、试探。熔断与试探是互斥且优先的门控状态；仅在非熔断、
    非试探时，最近窗口 W 内有计数失败或首个 token 后断流才显示为不稳，否则为健康。健康
    与不稳同等参与候选（不稳仅用于展示，不降权，沿用 CCH）。熔断的组合在本次选路中不参与
    候选，也跳过粘性优先，但不删除、不改写粘性缓存。普通试探只放行无粘性渠道的新会话，
    同一渠道×模型同时只放一个请求（试探名额）。「无粘性渠道」以 trace/thread 粘性缓存原值
    为准（`internal/server/biz/request.go:1652-1671`），不以粘性渠道是否仍在候选中推断。
    有试探资格时，试探组合与健康候选按同一优先级分组和负载均衡评分正常排序，不前置也不后置。
  - R2 转换：连续计数失败达到 N 进入熔断；熔断到期进入试探；试探连续计数成功 M 次回到
    非门控状态（按 R1 的窗口规则显示健康或不稳），计数失败则重新熔断且时长翻倍（有上限）。
    健康或不稳下计数成功一次即清零连续失败。翻倍级数在恢复后保留，恢复后持续无计数失败
    超过熔断时长上限才清零；其间再次熔断从已达级数继续翻倍。
  - R3 计数单位：一次请求在某 `(渠道, ActualModel)` 上的尝试（含对该组合的同渠道重试）
    结束时记一次结果；中途失败、最终成功记为成功（沿用 CCH），最终失败按该组合最后一次尝试
    的分类记录。同渠道重试可能切换到该
    渠道的另一个 ActualModel（`internal/server/orchestrator/outbound.go:761-765`），各组合分别记录。
  - R4 结果分类：计数成功、计数失败、仅不稳、不计入四类（口径见 R6）。流式请求以完整
    终态为成功，收到 HTTP 200 或首个 token 不算成功。试探遇到「仅不稳」或「不计入」时释放
    试探名额，只更新最近异常信息，试探进度不增不减，保持试探状态等待下一个请求，不重新
    熔断也不延长熔断。
  - R5 无健康候选时的最后一试（D3 的细化）：经模型、权限等既有准入过滤后，若没有健康或
    不稳的候选，先按普通试探规则尝试取得试探名额；因本请求无试探资格（已有粘性渠道）、
    全部仍处于熔断或试探名额已被占用而无法取得时，进入最后一试。最后一试优先选已到期的
    试探组合，没有则选熔断最早到期的组合，按试探处理，计数失败按 R2 翻倍。最后一试与普通
    试探共用试探名额，选中组合的名额已被占用则立即返回 D3 的通用 503，不记健康失败。最后一试
    只尝试一次，不做同渠道重试。该
    出口不得返回模型不存在错误（现有空候选会映射为 `ErrInvalidModel`，
    `internal/server/orchestrator/select_candidates.go:111-115`）。
- 失败口径（R6，参考 CCH `src/app/v1/_lib/proxy/errors.ts:992-1064` 并按 AH 适配）：
  - 计数失败：上游 5xx、网络错误、超时（含 408 与首事件/非流式响应超时）、首个 token 前的
    流中断、空响应检测命中、401/403（按普通失败计数，与 CCH 一致；现有自动禁用规则照常独立
    运作）。
  - 仅不稳：首个 token 后的流中断，不计入连续失败。
  - 不计入：429、400/404/422 及其他未列出的 4xx、客户端取消、本地 RPM 与排队拒绝、熔断
    自身跳过（含试探名额被占）、无状态码且非网络/超时的本地错误（如请求转换失败）。
  - 429 边界：429 不计入本熔断器。仅当上游带可解析的 `Retry-After` 时沿用现有渠道冷却
    （`internal/server/orchestrator/rate_limit_tracking.go:90-102`）；无有效 `Retry-After` 时只影响
    本请求的故障转移，后续请求仍可正常选择该渠道，本 topic 不新增兜底冷却。
  - 与 CCH 的差异：CCH 将 429 及未命中客户端输入白名单的 400 计为供应商失败；AH 中
    429 按上一条处理，400/422 视为请求问题，均不计入。
- 可观测与管理规则：
  - R7 渠道列表：按渠道汇总徽章（N 个模型熔断 / N 个模型不稳），提供「只看异常」筛选。
  - R8 渠道健康详情：每个上游模型一行，含状态、连续失败次数、最近错误与状态码、熔断
    剩余时间、下次试探时间及重置操作。查看要求 `read_channels`，重置要求 `write_channels`。
    重置完全清零该组合：连续失败、试探进度、翻倍级数、最近异常及各截止时间全部清除，回到
    健康，并释放试探名额。重置开启该组合的新统计周期：重置前已发出的请求照常完成业务响应，
    但其迟到结果不改变新周期的健康状态，也不得释放新周期持有的试探名额。
  - R9 统一视图：凭证自动禁用在健康详情中一并展示，机制保持独立。429 冷却不展示：其状态
    由各接口编排器各持一份（`internal/server/orchestrator/orchestrator.go:37`），合并为全局会连带
    改变上游 RPM/TPM 计数行为。
- 配置规则（R10）：系统级参数（N、首次熔断时长、上限、M、W）放入重试策略；渠道级只覆盖
  阈值 N，放入渠道 `settings` JSON（沿用现有可选指针字段惯例，
  `internal/objects/channel.go:220-240`），留空沿用系统值。阈值为 0 时关闭该渠道熔断：
  该渠道各组合既不门控也不计数，管理端显示「熔断已关闭」而非残留状态。阈值由正数改为 0
  时结束原统计周期；由 0 改回正数时按空白健康状态开启新周期，关闭前及关闭期间发起的请求
  结果不回写新周期（与 R8 重置同一语义）。阈值切换在该组合下一次被选路、记录结果或被管理端
  读取时观察并生效；不为配置变更增加跨服务通知。不为配置新增表字段。
- 生命周期（R11）：渠道停用、删除、归档或模型映射变更时不主动清理健康状态，只随时间演进
  或由管理员重置。条目数以实际用过的渠道×上游模型组合为上限，不做定期回收。
- 取消与收尾：选路、请求准入和管理端状态读取遵守调用方 context，渠道观察锁可取消等待，
  配置读取保持串行顺序。取消返回原 context 错误，不应用失败读取的默认配置，也不误计
  上游失败。尝试健康结果登记使用独立 10 秒预算；超时只释放匹配代次与票据的自身探测占位，
  不改变新代次、其他探测或恢复进度。
- 默认值：N=5；首次熔断 5 分钟，试探失败翻倍，上限 60 分钟；M=2；W=5 分钟。
- 明确不做：不改变上游四种策略的行为；不引入跨实例共享或健康状态持久化；不向上游发
  合成探测请求（试探只用真实业务请求：普通试探仅放行无粘性渠道的请求，R5 最后一试除外）；
  不替代 429 冷却与自动禁用；不稳状态不降权。
  会话归属、请求决策记录与 Webhook 见「健康门控会话归属迟滞与决策记录」。
- 代码：新策略与健康状态使用新文件，不改上游熔断实现：
  `internal/server/biz/health_gate.go`（状态机）、`internal/server/biz/system_health_gate.go`（配置）、
  `internal/server/orchestrator/health_gate_{selector,middleware,outcome,errors,load_balancer}.go`、
  `internal/server/gql/channel_health_gate{.graphql,.go,.resolvers.go}`、
  `frontend/src/features/channels/components/channels-health-gate-dialog.tsx`。
  上游文件只做追加式接入：`internal/objects/routing.go`、`internal/objects/channel.go`（渠道阈值字段）、
  `internal/server/biz/system.go`（策略常量、`RetryPolicy.HealthGate`、归一化调用）、
  `internal/server/biz/channel.go`（状态字段）、`internal/server/biz/channel_query.go`（筛选入参）、
  `internal/server/orchestrator/orchestrator.go`（负载均衡器、中间件、`finalize` 改写最后一试错误）、
  `internal/server/orchestrator/candidates.go`（选路钩子）、`internal/server/orchestrator/load_balancer.go`、
  `internal/server/orchestrator/outbound.go`（最后一试不做同渠道重试）、`internal/server/gql/` 的
  `system.graphql`、`axonhub.graphql`、`gqlgen.yml`、`axonhub.resolvers.go`（`QueryChannels` 一行筛选钩子）
  与生成文件；前端策略下拉（`frontend/src/features/system/components/retry-settings.tsx`、
  `frontend/src/features/apikeys/components/apikeys-*-dialog.tsx`、
  `frontend/src/features/models/components/models-association-dialog.tsx`、
  `frontend/src/features/models/data/schema.ts`）、`frontend/src/features/channels/`、
  `frontend/src/locales/`；用户文档 `docs/{zh,en}/guides/load-balance.md`。
- 迁移：无 schema 或 data migration；重试策略新增可选 `health_gate` 对象、渠道 `settings`
  新增可选 `healthGateFailureThreshold`，旧数据缺省走系统默认。
- 测试与 fixture：`internal/server/biz/health_gate_test.go`（状态机、翻倍与清零、代次失效、
  阈值 0 切换、归一化）、`internal/server/orchestrator/health_gate_outcome_test.go`（失败口径边界）、
  `health_gate_selector_test.go`（门控、粘性跳过、试探资格、最后一试选择）、
  `health_gate_orchestrator_test.go`（端到端熔断、503 与透传、流式首 token 后断流）、
  `internal/server/gql/channel_health_gate_test.go`（状态映射与计数）。
  `health_gate_context_test.go` 覆盖取消、配置代次与探测释放；
  `health_gate_load_balancer_weight_test.go` 覆盖新增高权重渠道、硬不可用候选后置、同权重分配、
  调试/生产排序一致及其他策略不变。真实 SQLite 连接池占满时，配置读取按 120ms deadline
  退出，同渠道另一请求按 20ms deadline 退出锁等待。相同新会话测试使用旧排序时选 10、
  当前实现选 15；biz/orchestrator/gql 完整测试及健康门控三轮 race 检查通过；无新增 fixture。
- 同步上游注意：策略枚举与前端策略下拉为追加式冲突点；上游若新增策略、改动负载均衡
  组装或自行实现熔断可视化，需逐条对照 D1–D7、R1–R11。

### 健康门控会话归属迟滞与决策记录

- 2026-11-09 历史偏好过期与标题延迟并发（本地实现，未发布）：完整历史的渠道偏好独立于 `responses_origins`，按项目、调用方 Key、对外模型和实际历史身份保存，闲置 1 小时过期、命中续期；成功完成后写回，过期不读旧来源表复活，继续普通 30 分钟绑定与优先级选路。原上游 ID 的严格接续仍使用持久来源记录。无 schema/data migration；新缓存命名空间 `responses-affinity:v1`，内存或 Redis 单一权威存储。
- 同批标题处理：仅 HTTP 流式 `thread_title` 在 10 秒无实际输出后并行启动剩余候选，保留原请求、先有实际输出者胜出；最多两条在途，沿用普通模型映射和重试／准入限制。请求只建一条主记录，各尝试独立记录与结算，落选使用 `hedge_lost`；普通聊天和单渠道不缩短等待。流水线拆出准备阶段，编排中间件按尝试独立创建。同步上游时核对准备／执行边界、上下文凭据隔离、主记录发布权、用量结算和流式关闭；行为见中英文负载均衡指南。
- 同日独立复核修正：备用预算拒绝不取消已准入的原尝试；失败后的渠道切换保留配置退避，禁止重发的错误阻止后续新尝试但保留已在途执行。各渠道真实错误与共享停止原因分别完成健康统计，落选状态在流及账务结束后记录。输出等待仅在实际竞速分支启用；流式历史偏好延至成功交付确认后写回。定向回归覆盖真实预算预占／结算、三候选停止、双分支已就绪、取消与写出失败，完整验证及环境限制见[本轮记录](../.agent/summary/session-affinity-title-hedge-20261109.md)。

- 2026-11-04 续聊切换（已随 `.syh.16` 发布）：参考 CCH `0c508eaa` 原来源停用后重新选路的行为，完整历史仅优先原来源，并保留允许的 Responses 备用渠道；停用、删除、退出候选、冷却及来源查写失败不再作为本地主流程门禁。原始响应 ID 或实际输入末项密文确定最新偏好，A→B 后混合历史继续优先 B。凭据／地址失效可使用有效配置，地址故障转移按“原地址、其余优先级”覆盖列表首／尾。仍依赖上游 ID 的请求保持严格来源检查；健康、权限、重试预算和输出后／结果不确定禁重放边界不变。无新迁移；来源查写与真正历史恢复分开处理。下面 `.syh.15`、`.syh.14` 的硬绑定描述保留为发布历史，当前行为见中英文负载均衡指南。定向验证与限制见[本轮记录](../.agent/summary/continuation-fallback-progress-20261104.md)。

- 2026-11-03 来源流程修正（已随 `.syh.15` 发布）：现场复现 `.syh.14` 按 trace/thread 最后成功请求误绑跨模型与同模型分支，以及中断历史可恢复但来源丢失。新增独立 `ResponsesOrigin` schema，按实际响应 ID／密文指纹登记与查询来源；完整输出项、压缩结果和中断快照使用相同证据，元数据独立于正文缓存。限制实际渠道、凭据和上游身份，未知来源不凭空绑定。请求新增 `failure` 字段，恢复、准入和选路前登记请求并向现有后台诊断展示拒绝原因，不伪造上游执行。自动 schema 升级，不新增 data migration；保留已发布迁移。旧版本仅保留精确响应 ID 的证据读取，以下 `.syh.14` 的 trace/thread 推断描述为历史行为。代码与验证见[本轮记录](../.agent/summary/responses-origin-fix-progress-20261103.md)，行为说明见中英文负载均衡指南。同步上游须核对来源表唯一索引、输出登记时机、请求登记顺序、协议转换与重试边界。
- 同日独立审查补齐（未发布）：来源写入失败停止对应内容交付与缓存，不重放上游；覆盖 `response.done` 和可选空 `status`，补齐新旧凭据证据冲突判断，保留多地址配置下原地址的安全重试。后台区分上游完成与网关交付失败，显示来源保存阶段并将请求级失败加入复制诊断。独立 `gpt-6.1-sol / max` 复审、定向回归和本地真实 API／后台联调见[审查记录](../.agent/summary/responses-origin-review-20261103.md)；PostgreSQL／MySQL 实际升级及生产新版本效果仍未验证。

- 2026-11-03 两轮复审补齐旧记录在同一请求内固定首次实际凭据的重试行为，以及混合接口渠道按每模型协议筛选后再应用健康门控。定向测试通过，独立 `gpt-6.1-sol / max` 对修正后代码的复核无待处理项，本地阶段验收通过，代码保留本地。详见[两类故障阶段复审](../.agent/summary/responses-stage-review-20261103.md)。

- Responses 加密续聊来源恢复已随 `.syh.14` 发布。携带加密历史或未展开响应 ID 的请求，按项目、调用方 API Key、响应 ID 或 trace/thread 查询成功记录并约束渠道与可恢复凭据。来源约束作用于各选路策略，健康门控继续负责准入。未知来源走常规选择，来源不可用或凭据匹配失败返回明确的续聊错误。实现位于 `internal/server/{biz,orchestrator}/responses_continuation_route.go`，相关测试覆盖缓存丢失、失败记录、作用域、旧记录及同渠道重试。固定来源后，多模型配置仍按当前模型的错误重试资格判断，避免将其他模型的存在误判为恢复机会。执行快照新增可选 `key_ref` 字段，GraphQL 继续使用既有映射，凭据引用仅用于内部选路。无 schema/data migration。行为说明见中英文负载均衡指南。

- 状态：已实现。相关提交：`a4ffb86d`、`328cb528`、`dd5e17d3`。
- 会话归属迟滞由「健康门控路由策略」提供。Responses 续聊来源约束独立应用于五种选路策略。
- 动机：会话粘性在每次尝试前改写（`internal/server/orchestrator/request_execution.go:105-113`、
  `internal/server/biz/request.go:1269-1283`），故障转移后又被下一次波动切回，每次切换
  都可能落到冷缓存、推高费用。管理端也看不到某次请求为何跳过或转移渠道，熔断发生时
  无通知。
- 参考：CCH 的会话绑定同样只在成功时写入，但故障转移成功即改绑、健康时迁回更高优先级
  供应商（`src/lib/session-manager.ts:1659-1757`），无迁移迟滞，R1 的 thread 主键与 R3–R5
  为 AH 自有需求；
  决策记录参考 CCH 请求表的 `provider_chain` / `routing_trace` jsonb 列
  （`src/drizzle/schema.ts:571-575`）；Webhook 参考 CCH 开闸告警。
- 业务场景（用户确认）：会话不因单次波动在渠道间来回切换，也不长期停在失败渠道上。
- 已确认决策：
  - D1 有效缓存保护窗口内不主动迁回，窗口过期后按当前健康候选与权重重新选择。
  - D2 v2 归属必须有明确有效截止时间；缺失、过期或无
    截止时间的记录均按新会话处理，不再从旧 v1/previous-channel 记录恢复归属。
  - D3 K 为系统级参数，放在重试策略的健康门控参数中，不提供渠道覆盖。
  - D4 决策记录包含：请求开始时的归属渠道×模型、因熔断被跳过的渠道×模型、是否临时转移、
    是否最后一试、本次是否迁移（迁出、迁入与原因：归属熔断或连续 K 次转移）。
  - D5 Webhook 只在首次熔断与恢复时发送；熔断期间试探失败、翻倍延长不发送。
- 会话归属规则：
  - R1 会话主键：有 thread 时，归属与连续转移计数只以 thread 缓存为权威，选路不读取、不被
    任何 trace 旧值覆盖（现有选路 trace 优先，`internal/server/orchestrator/candidates.go:749-776`，
    `health-gated` 下需改为 thread 优先）；没有 thread 时才用 trace。成功提交迁移时同步改写
    当前 trace 的归属，仅用于一致性与展示，不是 thread 归属生效的前提。归属保护窗口默认
    5 分钟，最终出站 Anthropic 请求含合法 1 小时缓存断点时为 1 小时；窗口结束按新会话处理。
    只有原归属自身成功或实际迁移才续期，临时故障转移只更新计数，不续期旧归属。
    该窗口依据请求声明，不代表已确认上游命中；D1 不迁回只在有效窗口内保证。
    归属以渠道为单位，「归属渠道×模型」指归属渠道上本次请求选用的上游实际模型。仅在
    `prefer_previous_channel` 粘性模式下生效；粘性关闭时不读写归属。
  - R2 归属只在请求成功时写入，失败尝试不改写。提交时以会话当前归属为准重新计算（按会话主键进程内串行），
    归属新建或迁移时建立 Generation，正常续期保持不变；完成回调校验所选世代，旧请求
    不得改变新归属，即使过期后重新选择的是同一渠道。多实例共享缓存时不保证跨实例串行。
  - R3 单次故障转移：由备用渠道完成本次请求，归属不变且不续期；下个请求仅在保护窗口
    仍有效时回归属渠道，过期后重新选择。
  - R4 迁移条件：本次请求结束时归属渠道×模型处于熔断或试探（未获本次准入，含本次请求自身触发的熔断），或同一会话连续 K 次
    请求都需故障转移才完成；归属渠道不在本次候选中也按故障转移计数。迁往完成该次请求的渠道，
    计数清零。归属渠道直接成功时连续转移计数清零；请求整体失败或客户端取消时计数不变。
  - R5 迁移后不迁回（D1）。
  - R6 归属渠道×模型已熔断时不参与粘性优先及同渠道重试，但仍可按阶段一 R5 成为最后一试；
    未熔断时沿用现有粘性候选零次同渠道重试（`internal/server/orchestrator/outbound.go:694-699`），
    失败即转移。
- 归属存储与收尾：配置两级缓存且有 Redis 时，归属直接以 Redis 为权威读写，不经过异步
  L2→L1 回填，避免旧值覆盖新归属；未配置 Redis 时使用内存。逻辑有效期以 ExpiresAt 为准，
  物理缓存额外保留 30 分钟有限宽限期用于迟到结果判断，不延长黏性。会话/路由记录登记使用
  独立 10 秒预算，包含可取消的会话锁等待；其他策略的缓存模式不变。
- 决策记录与通知规则：
  - R7 请求决策记录：请求表新增可空 JSON 字段，内容见 D4，请求详情页展示；仅 `health-gated`
    请求写入，请求结束（非流式完成或失败、流式关闭）时写一次；渠道名称按选路时快照保存（归属渠道
    不在候选中时按当时的渠道记录补齐）。
  - R8 Webhook：新增渠道×模型熔断（`channel.health_gate_opened`）与恢复
    （`channel.health_gate_recovered`）事件，复用现有通知器（按事件名匹配订阅，
    `internal/server/biz/webhook_notifier.go:144-170`），异步发送，不在健康状态锁内调用；
    系统 Webhook 设置界面需增加事件选项。事件为进程内转移，多实例不去重。
- 默认值：K=2（`owner_failover_threshold`，≤0 归一为 2）；归属渠道同渠道重试 0 次（沿用现状）。
- 代码：新逻辑放在新文件：`internal/server/biz/session_owner.go`（归属缓存读写、决策持久化）、
  `internal/server/biz/health_gate_notify.go`（熔断转移异步通知）、
  `internal/server/orchestrator/health_gate_session.go`（归属判定与决策提交）、
  `internal/objects/request_routing.go`（决策记录类型）、`internal/server/gql/request_routing.graphql`。
  `internal/server/orchestrator/session_owner_ttl.go`（最终出站声明的保护期）、
  `internal/server/orchestrator/outbound.go`（保存最终传输请求对象）。
  阶段一文件扩展：`internal/server/biz/health_gate.go`（转移回调，锁外调用）、
  `internal/server/biz/system_health_gate.go`（K）、`internal/server/orchestrator/health_gate_selector.go`
  （thread 优先归属、跳过项与最后一试快照）、`internal/server/orchestrator/health_gate_middleware.go`（成功时提交）。
  上游文件只做追加：`internal/server/biz/request.go`（归属缓存字段）、`internal/server/biz/webhook_notifier.go`
  （两个事件、`.Model.ActualModel` 与 `.Trigger.OpenUntil` 模板变量）、`internal/ent/schema/request.go`（字段）、
  `internal/server/orchestrator/request_execution.go`（`health-gated` 下尝试前不写粘性缓存）、
  `internal/server/orchestrator/orchestrator.go`（每个 Process 的决策槽位）、`internal/server/gql/system.graphql`、
  `internal/server/gql/gqlgen.yml` 与 ent/gqlgen 生成物；前端 `frontend/src/features/requests/`（路由决策卡片）、
  `frontend/src/features/system/components/{retry-settings,webhook-settings}.tsx`、`frontend/src/features/system/data/system.ts`、
  `frontend/src/locales/`；用户文档 `docs/{zh,en}/guides/load-balance.md`。
- 迁移：请求表新增可空 JSON 列 `routing_decision`，由 ent 自动迁移，无 data migration。
  归属缓存为 `axonhub:routing:session-owner:v2:{thread|trace}:%d`，包含 ExpiresAt 与 Generation；
  不读取缺乏可证明有效期的 v1/previous-channel 记录。首次升级后原会话重新选路一次，
  避免继承已无缓存收益的旧黏性。旧 `previous-channel:v1` 保持整数值形状，供其他策略使用，
  不作为健康门控恢复归属的来源。无新增 schema/data migration。
- 测试与 fixture：`internal/server/biz/session_owner_test.go`（thread 权威、过期与旧值拒绝、
  显式截止时间、活跃续期与临时转移不续期、缓存读错误、决策读写）、
  `internal/server/biz/health_gate_test.go`（只在首次熔断与恢复产生转移、回调锁外可重入）、
  `internal/server/biz/health_gate_notify_test.go`（事件订阅匹配、渲染字段、异步桥接）、
  `internal/server/orchestrator/health_gate_session_test.go`（单次转移保留归属、连续 K 次迁移、归属熔断立即迁移、
  归属成功清零、失败与取消不写、流式仅完成后提交、粘性关闭不读写）、
  `internal/server/orchestrator/health_gate_selector_test.go`（跳过项、最后一试剔除、归属优先）。
  `health_gate_product_test.go` 覆盖只有渠道 10 → 新增 15 → 新 thread 选 15，有效旧会话仍选 10，
  空闲 6 分钟或 31 分钟后选 15，合法 1 小时声明仍有效时保持 10；
  `session_owner_ttl_test.go` 覆盖最终出站断点及覆盖操作。另覆盖临时转移不续期、旧请求迟到
  不改变新世代、旧键不继承及两级配置下 Redis 权威读写。空闲用绝对截止时间推进，旧
  30 分钟物理过期用 Redis 模拟时钟验证。三包完整测试及归属三轮 race 检查通过；无新增 fixture。
- 同步上游注意：在 `request_execution.go`、`candidates.go`、`biz/request.go` 中按策略分支
  改变粘性写入时机，为冲突高发点；上游改动粘性缓存或请求表结构时需逐条对照 R1–R8。

### 渠道标准价格引用与持久倍率

- 缓存价格转换（2026-11-06，已随 `.syh.19` 发布并部署双机）在现有模型定价弹窗增加默认关闭的开关；开启后互换 5m 与 1h 计费价格。复用渠道设置 JSON、事务保存与请求成本快照，按所选上下文／时间段价格档取对应时长专用价或基础价，再应用模式分项和对应倍率。真实写入数量及实际时长保存在原有用量字段中，旧记录使用当次证据。
- 请求、详情和自助用量共用费用组件，金额第一行、所有计费标记第二行，实际缓存时长仅显示一个，1h 优先。普通 5m 蓝色描边、1h 紫色描边，转换统一琥珀底色，悬浮展示对应关系。导出格式 4 保存规则，旧格式导入沿用当前缓存计费选择。通用渠道编辑保留该配置，复制渠道继承配置。
- 本项扩展既有 JSON 与 GraphQL，无 schema/data migration。主要文件为 `internal/objects/cache_write_billing.go`、`internal/server/biz/channel_price.go`、`request_cost_snapshot.go`、`service_tier_cost.go` 及前端模型定价和共用成本组件。定向用例覆盖单价选择、零价、双时长、上下文和模式、快照、预算、自助回读与标记。
- 独立审查与页面自检补齐预算预占的时长映射及按候选价格模式选倍率、固定费用切换 Token 计价时保留原始数量、详情查询实际时长及双时长费用合计；定向回归覆盖双向转换。发布不代表已验证真实供应商账单。
- 第二次独立复审补齐“实际时长已知但缓存费用分项缺失”的徽标：三处入口透传原始5m／1h，未知费用不造金额或转换高亮；14项组件回归与三页回读通过，390×844实际窄屏补验完成。

- 关联规则计费（2026-11-19，未发布）：渠道独立价优先。模型关联可选择按实际转发型号查启用模型的标准价；旧关联按入口模型价。管理预览、逐次执行价格、预算和用量需一起核对。[配置与行为](zh/guides/model-management.md#设置关联的计费模型)。

- 渠道测试入口（未发布）：加载完整价格再建立执行成本快照，避免测试请求漏计价；保留明确零价和模型标准价回退规则。`channel_test_pricing_test.go` 定向回归通过，记录见[本阶段汇总](../.agent/summary/request-stage-review-20261101.md)。无新增 schema 或 migration。

- 2026-10-31 独立复审追加（待提交）：自动补缺价与前端一键匹配共用后端模型规则解析，精确优先、规则按优先级 / ID，保留管理价格的启用 / 禁用资格并排除归档。具体渠道 ID 与来源规则分开，不覆盖已有零价，不从胜出无价规则继续找次级价格。倍率重新应用的迟到回包在删行 / 换模型后失效。模式计费补齐取消终局、无效字段类型、交错无效声明冲突及 WS done 结束边界；成本徽标采用 CCH 橙 / 紫配色。独立 6.1-sol / max 复核及定向回归通过，范围与限制见上述复审记录。

- 加速分项及刷新交互（2026-10-31，待提交）：在上述模式能力上增加默认倍率、Token 分项倍率／指定单价／明确未配置和档位覆盖；官方比例／绝对单价主动预览应用，冻结模型／版本／日期／范围及各项最终价格。预算和恢复共用解析，自助及管理 GraphQL 共用证据；渠道复制独立，时间段替代上下文。仅扩展既有 JSON，无新迁移。请求／线程／追踪共用刷新控件在定时期间仍能手动刷新，关闭移至下拉。维护时核对四级继承、0 与空、官方范围、缓存变体、旧快照及定时保留语义，见[分项验收](../output/implementation/axon-item-pricing-20261031/verification.md)。
- 加速模式及上下文证据（2026-10-31，待提交）：模型与渠道价格共用 Fast / Ultrafast 官方版本和自定义倍率；渠道启用并选择上游优先或客户端依据，参考价仍为复制语义。有效终局优先，缺失按客户端；保存执行时价格与最终依据，预算预估 / 结算 / 恢复及成本悬浮一致。成本金额旁显示模式及实际命中的 `1M`，固定费用不乘模式；0 倍率保留基础项目和分段单价。新增 `objects/service_tier.go`、`biz/service_tier_cost.go`、`orchestrator/service_tier.go` 与共享前端价格 / 证据组件，GraphQL 由生成器更新。仅扩展既有 JSON，无 schema/data migration；旧模式计费默认关闭，导出 v3 读取兼容旧格式。测试及本地接口 / UI 证据见[本轮方案与验收](solutions/openai-service-tier-billing-20261031.md#12-实现与验收结果)。
- Responses 渠道模式覆写（2026-11-16，已随 rc1-fork.7 发布并更新双机）：请求设置新增不覆写／标准／Fast／Ultrafast，专用配置优先于通用请求体覆盖，作用于实际出站 Responses HTTP／WebSocket，换渠道重新取值；不作用于 compact。保留原始请求与三方档位证据，计费依据不变。扩展现有渠道 JSON 与 GraphQL，无数据库迁移；同步补齐同一弹窗的局部保存输入。使用说明见[渠道请求设置](zh/guides/channel-management.md)。维护时核对四档回读、透传、覆写顺序、重试隔离及默认恢复；定向用例位于 `orchestrator/responses_service_tier_test.go`、`gql/channel_service_tier_override_test.go` 和前端 `channels-settings-selection.test.mjs`，本地接口与页面保存回读已验收，未调用真实上游。
- 请求日志与 API 密钥用量明细共用档位标记。模型名旁的 Fast / Ultrafast 取自最终执行发给上游的档位，即使没有费用明细也可展示。金额下方按费用明细显示计费档位和长上下文 1M。同步上游时核对重试归属、未发出请求、无渠道权限的读取以及两个 GraphQL 接口。发送凭据保存在现有执行记录的 JSON 中。同步上游时还需验证 WebSocket 写入中断、本地模拟回包及 HTTP 提前拒收正文（含压缩）时的标签。
- Responses 渠道加速档位（2026-11-18，本地实现）：保留原有四档覆写，新增独立 Fast／Ultrafast 能力及跳过或降档策略。核对逐次选路、重试、Codex 可见目录、按最终发送档位预留与结算、旧快照恢复和设置回读。扩展现有 JSON 与 GraphQL，未新增数据库迁移。见[方案与验收](solutions/responses-channel-service-tiers-20261118.md)。
- 渠道请求设置统一管理 Responses 支持档位、强制档位和计费策略；新建渠道默认仅标准、允许降档、优先上游回报。模型价格 v5 导入导出不覆盖渠道请求策略。维护时核对新建／复制与旧强制档位选路，覆盖 Responses 跨聊天协议降档的实际发送及计费、固定档预算与结算，以及旧价格接口保存时保留当前策略。

- 行为：渠道定价引用模型模块维护的完整价格，支持按渠道模型 ID 一键匹配，也可为
  指定渠道模型选择其他标准价格；带入基础单价、全量阶梯、缓存变体及时间覆盖，
  引用后仍可修改。无标准价格的模型不覆盖既有渠道价格，不再从外部目录填充。
- 倍率：按渠道独立保存，缺省为 1，支持显式零值；基础价格不随倍率改写，各类单价
  输入框右侧同一行只读展示实际价格，不另占一行。保存时将倍率写入价格版本快照，
  倍率变更生成新版本；历史版本不重算，普通渠道设置修改不覆盖倍率，自动补缺及
  渠道复制继承倍率。
- 交互：定价窗口使用视口高度，编辑区独立滚动，顶部引用与倍率、底部操作区固定；
  各行价格输入框等宽，每档提供基础价倍数及整档填充，包含缓存变体，填充后可单项修改；
  新版导出同时保存倍率与基础价格，旧数组格式导入按倍率 1 承接。
- 提交：`2eca7c59`（渠道标准价格引用、持久倍率与价格编辑交互）。
- 代码：`frontend/src/features/channels/components/channels-model-price-dialog.tsx`、
  `frontend/src/components/model-price-editor.tsx`、`internal/server/biz/channel_price.go`、
  `internal/server/biz/cost_calc.go`、`internal/objects/channel.go`、`internal/objects/price.go`、
  `internal/server/gql/price.graphql`。
- 迁移：无新增表字段或迁移；渠道设置、当前价格及历史版本使用兼容的 JSON 可选
  字段，旧数据缺省倍率为 1。备份保留倍率快照，不从当前渠道设置重算历史价格。
- 测试与 fixture：`internal/server/biz/channel_price_test.go`、`internal/server/biz/cost_calc_test.go`、
  `internal/server/biz/channel_auto_model_price_test.go`、`internal/server/biz/channel_model_sync_test.go`、
  `frontend/src/features/models/pricing.test.mjs`；无新增 fixture。

### 模型权威定价与全量阶梯

- 文字／图片输入分项（2026-11-05，已随 `.syh.18` 发布并部署）：新增文字输入、图片输入及对应缓存价格项，保持通用价目原语义；拒绝同组总价与分项并存，成对配置并支持显式零价。统一计算、历史价格快照、预算与现有明细共用分项；预估输入使用候选最大金额，避免重复预留。旧单价摘要不能表达分项时返回空值，模型信息接口补充完整 `pricing.items`。
- OpenAI Images 转换保留文字／图片数量及可选缓存细分；缺失或不一致的必要数量保留未定价原因。`usage_logs` 新增四个可空分项列，由 Ent 管理结构升级；历史行保持 NULL，不推算或改账，无新增 data migration、不修改已发布迁移。已对照直接上游 `v1.0.0-beta10-fork.7` 的用量表定义；同步上游时核对新列和用量字段语义。用量归档继续保留汇总金额和总 Token，不增加归档分项重算能力。
- 主要实现与回归：`internal/objects/token_pricing.go`、`internal/server/biz/token_pricing.go`、同名测试、`llm/transformer/openai/image_outbound_test.go`、GraphQL 模型价格保存回读及现有前端价格测试。详细行为与真实调用边界见[分项计费](zh/guides/cost-tracking.md#文字与图片输入分项计费)。
- 本轮验证：转换器、价格校验、计算／预算、SQLite 保存回读与旧表升级、GraphQL 创建查询及模型信息接口定向回归通过；前端价格与明细 27 项通过。内置浏览器完成隔离库创建、编辑保存、重新打开和列表显示验收。受影响 TypeScript 文件对照 HEAD 均为同样 5 条既有渠道校验诊断。只读参考 CCH `0c508eaa` 的图片 token 定价，并通过同数字对照测试；未运行真实 Image 2.6、PG/MySQL 升级、lint/build，未部署。完整命令与限制见[实施记录](../.agent/summary/image-token-pricing-20261105.md)。 独立 `gpt-6.1-sol / max` 复审后补齐部分缓存核验、递减阶梯预估、加速模式编辑入口及费用明细／概览；定向回归和组件补验通过，最终复核无剩余阻塞项。

- 2026-10-31 价格继承修正（未发布）：删除创建、编辑、批量创建／导入、复制补缺和模型同步中的自动价格复制。未配置渠道价时继续使用请求命中的模型标准价（支持正则及上游别名），只在主动同步／引用并保存后形成独立价格。已存在的渠道价格、显式零价和历史请求计费快照保留。原一键填充明确为手动同步，选择模型不再自动覆盖价格；同步按渠道具体 ID 匹配，别名需手动引用。无 schema／迁移变化，验证见[价格继承验收](../.agent/summary/channel-price-inheritance-20261031.md)。本条替代下述历史自动补缺行为。

- 行为：模型新建、编辑及目录批量导入统一保存完整标准价格，列表和详情展示基础价格、
  全量阶梯及缓存写入变体。直接展示并编辑已有价格，不设「模型定价」开关，不因开关
  清空或重建价格；零价与未填写价格区分。
- 图片规格计费：原价格行新增 `image_fixed`，渠道、模型与分时价格共用编辑器；默认自动识别，
  可关闭并用宽高比较、任一／全部条件和顺序规则配置。每张最终图片只命中第一条并相加；
  没有 Token 用量也记录费用，未知规格总价为空，保留逐张明细及信息来源。自动分档口径及
  反代／异步接口边界见[成本追踪](zh/guides/cost-tracking.md#图片规格固定费用)。
  代码：`internal/pkg/imagebilling/`、`internal/objects/image_pricing.go`、
  `internal/server/biz/image_cost.go`、`internal/server/orchestrator/image_cost.go`、
  `frontend/src/components/image-price-editor.tsx`。配置与证据使用现有 JSON 字段，无新增表或迁移；
  旧模式和历史价格不变。测试覆盖逐张相加、手动首条匹配、未知计价、无 Token 记账、倍率、
  自助用量明细与价格表单校验；独立审查后补齐自动／手动草稿独立保存、Chat 多模态流聚合、
  Codex 完结结果识别及 Gemini 思考图片排除回归。涉及 `llm/transformer/{openai,gemini}/`
  的聚合元数据保留，不改变上游接口或新增迁移；本地验收与定向复审通过，纳入 `.syh.7`。
- 全量阶梯：输入总 tokens（含缓存）严格超过所填阈值时，全部计费项使用命中档位
  单价；支持多档，以及一次按基础价倍数填满整档后单独改价。填充倍数只是编辑操作，
  不作为另一项计费倍率存储。既有时间覆盖命中时仍优先整组替换价格。
- Anthropic 官方目录导入：provider 为 `anthropic` 且基础价同时含输入价与写缓存价时，
  追加 `one_hour` 写缓存变体，单价为输入价的 2 倍（十进制精确乘法）；每档阶梯按自己的
  输入价计算。5 分钟写入使用基础写缓存价，不额外添加 `five_min`。其他 provider、缺任一
  基础价时不推算；导入后可编辑或删除变体，已有模型不自动回填，需要时手动补价或重新导入。
  该规则补足上游目录仅提供 5 分钟写缓存价的缺口，倍数依据 [Anthropic 官方定价](https://platform.claude.com/docs/en/build-with-claude/prompt-caching#pricing)。
- 编辑交互：新增计费项和缓存写入变体的价格留空，明确填写的零价保留；新增阶梯阈值
  留空且填写有效阈值前不能保存，已有阶梯照常回显。添加按钮显示「添加计费项」，
  当前可兼容的项目齐全时禁用并显示「已添加全部计费项」，删除一项后恢复可用。
- 目录选模：切换模型时同步重置价格及阶梯表单数组，无阶梯时清空数组，价格行与阶梯开关
  按已导入数据正确回显，不残留旧模型档位。
- 兼容：旧模型卡价格在 JSON 读取时转换为完整价格，旧成本字段仅作只读摘要；明确
  清除后不会从旧摘要恢复。已有渠道价格、历史价格版本和旧逐项阶梯计算不变。
- 渠道：既有自动补缺逻辑复制完整模型价格（含阶梯和缓存变体），不覆盖已有渠道价格；
  渠道引用、编辑及倍率衔接见「渠道标准价格引用与持久倍率」。
- 请求回退（2026-10-31，已实现并通过阶段验收）：渠道缺少实际出站模型价格时，使用选路已解析的模型标准价，支持正则匹配与上游模型别名；显式渠道零价仍优先。执行快照内保存模型完整价格与输出上限，响应费用、用量日志和预算共用，不回填历史未计价记录。无新增 schema 或 migration。新增 `request_cost_snapshot_test.go` 覆盖请求及 Key 用量一致、价格持久化、零价优先；编排层覆盖匹配模型到执行的传递，原有费用／图片／预算／备份定向回归通过。记录见[本轮实施与验收](solutions/usage-request-improvements-20261031.md)。
- 提交：`93e5878e`（权威模型定价与全量阶梯）；`2eca7c59`（渠道完整价格引用、倍率衔接与阶梯填充交互）。
  `bf37dae1`（Anthropic 官方目录一小时写缓存价）。
- 代码：`frontend/src/features/models/components/models-price-editor.tsx`、
  `frontend/src/features/models/data/pricing.ts`、`frontend/src/components/model-price-editor.tsx`、
  `internal/objects/model.go`、`internal/objects/price.go`、`internal/server/biz/model.go`、
  `internal/server/biz/cost_calc.go`、`frontend/src/features/models/components/models-batch-create-dialog.tsx`；
  定价说明见 `docs/{zh,en}/guides/cost-tracking.md`。
- 迁移：权威价格与阶梯使用既有模型卡 JSON；文字／图片分项用量增加上述可空列。模型卡旧数值摘要可正常读取，无法汇总的新增分项摘要为空。已重新生成 Ent 和 GraphQL 代码。
- 测试与 fixture：`internal/objects/model_test.go`、`internal/objects/price_test.go`、
  `internal/server/biz/model_validation_test.go`、`frontend/src/features/models/pricing.test.mjs`，
  覆盖旧价格兼容、全量阶梯校验、价格保存与清除、整档填充、零价与未填写价格的区分，以及
  Anthropic 来源的一小时价格、各阶梯独立计算、其他来源与缺价时不推算；无新增 fixture。
- 同步上游注意：上游若调整目录导入或提供独立一小时写缓存价，应核对 `priceFromCatalog`
  并优先使用目录值，避免重复推算。

### API 密钥费用分析

- 行为：仪表盘按 API 密钥汇总请求数、Token 数和费用，以费用排名，并可展开查看
  模型明细；默认全部收起。
- 筛选：支持密钥模板，以及今天、昨天、本周、本月和全部时间；自然日边界使用
  系统设置中的时区。
- 提交：`d3d4160e`（新增功能）；`7415d058`（统一系统时区日期边界）。
- 代码：`frontend/src/features/analytics/`、`internal/server/gql/analytics.graphql`、
  `internal/server/gql/analytics_helpers.go`。
- 迁移：无。
- 测试与 fixture：`internal/server/gql/analytics_helpers_test.go`、
  `frontend/src/features/analytics-date-range.test.mjs`、
  `scripts/e2e/fixtures/api-key-analytics.sql`。

### API Key 自助用量页

- 请求日志与项目请求页共用滚动触发、刷新控件、平稳更新和逐条插入逻辑。自助用量及管理员分组用量保留各自鉴权和分页入口，滚动续读按创建时间和请求 ID 定位。合并上游时核对两套 GraphQL 接口的游标、分组成员变化后的列表重置，以及刷新时的日志和统计回读。

- 2026-11-10 增量（纳入 beta12-fork.5）：分组新增默认关闭的 `show_channel_in_self_usage`，创建、单组／批量修改、查询回读和备份恢复同步支持。自助与管理分组日志在同一响应返回 `channelVisible` 和可空 `channel` 公开展示对象，按当前归属控制；复用后台最终执行选择规则，名称优先历史快照，不开放凭据或诊断数据。Ent 自动扩展分组表，无手写 schema/data migration。
- 模型校验补齐每次执行的模型、上游模型与状态，并传入请求状态；渠道开关不影响模型校验。日志列序为请求 ID、渠道、模型。共用页面外壳提供标准／宽屏／铺满，默认 1600px 宽屏，浏览器保存偏好且不触发数据重查。查询仅对本页批量读取，关闭开关跳过渠道查询。升级时保留默认关闭、旧备份缺字段关闭、`nil` 与 `false` 的编辑区别，以及两套 GraphQL 的字段同步。
- 渠道展示追加对齐后台公共单元格：倍率、首次／连续复用／切回复用状态、标签与公共悬浮详情；不展示上游密钥提示、备注或诊断入口。后台与自助共享展示组件及历史状态查询；状态失败只留空标记，不阻塞日志。显式保留自助页采用结果的协议／推理信息，避免最后失败尝试覆盖。
- 定向查询、权限、升级和备份回归及真实 SQLite 页面联调完成；缓存预热后 1／20 行日志均 13 次查询，关闭展示跳过渠道详情及会话历史两次查询。同步修复分组菜单打开编辑弹窗后遗留鼠标锁的问题；两条模型提示不再指向自助页不存在的详情入口。验证条件、类型检查存量限制和实际截图见[本地验收记录](../.agent/summary/self-usage-display-20261110.md)及[本地独立复核记录](../.agent/summary/self-usage-review-20261110.md)（记录位于本机忽略目录）。

- 2026-11-05 精度范围纠正（已随 `.syh.19` 发布）：统计区使用系统小数位；请求日志不给共享 `CostCell` 传入精度覆盖，恢复后台请求页的金额 6 位、单价 2–6 位规则。此前将设置传入日志超出了需求范围。

- 2026-11-05 增量（已随 `.syh.18` 发布）：Key/分组统一独立 `/self-usage` 入口；分组入口携带明确项目与分组编号并继续走管理权限，原子页仅重定向。默认近 7 天；Token 使用 K/M/B 并保留精确悬浮值；模型行增加缓存命中率，成本精度由元数据返回系统设置。
- 请求日志复用管理端模型、状态、缓存、耗时组件；自助接口仅增加已授权请求的执行模型、推理强度、协议、HTTP 状态、缓存变体及共享测速结果，不返回渠道、服务商、正文或凭据。模型悬浮支持多执行模型；查询按当前页批量读取精简字段，无数据库迁移。
- 请求列表与 API 密钥用量明细共用三行耗时展示。首字按 10／30／60 秒、总耗时按 1／3／5 分钟依次从绿转为琥珀黄、橙、红。色条上端对应首字，下端对应总耗时；缺一项时只用已有值的颜色，两项均缺失时留空。输出 TPS 沿用后端速度值。
- 回归：`TestSelfUsageRequestDisplayMetadata`、`TestSelfUsageMetaUsesSystemCurrencyDecimals`、既有自助用量/管理分组权限用例及自助 GraphQL 认证链覆盖字段映射和权限边界。


- 当前工作区入口增量：API 密钥列的“用量”在新标签页打开 `/self-usage`，原列表保留；只对已启用 user/personal Key 提供入口。目标页使用独立会话存储和查询缓存，不改父页会话，跳转前断开 opener；被拦截时明确提示。无 URL 凭据、权限或数据库迁移变化。实现：`frontend/src/features/apikeys/components/apikeys-columns.tsx`、`frontend/src/features/self-usage/session.ts`；`session.test.mjs` 覆盖多页隔离、弹窗和会话存储失败。

- 状态：已实现。相关提交：`58f73057`、`1c5509ae`。
- 动机：只持有 API Key 的使用者无法查看自己的用量。普通推理 Key 可达的路由只有推理与模型列表
  （`internal/server/routes.go:170-259`）；上游 beta10 的 `apiKeyQuotaUsages` 只接受
  service_account 类型的 Key，需要 `read_api_keys`，可查同项目内隐私规则允许的非 personal Key，
  且只返回已配额度的 profile（`internal/server/middleware/auth.go:129-151`、
  `internal/server/gql/openapi/openapi.graphql:146-182`、`internal/scopes/rule_apikey_scope.go:78-87`，
  上游 PR #1779、#1838）；管理端的 Key 统计与请求列表需要用户 JWT，按项目授权后可见项目内
  非 personal Key 及本人的 personal Key，项目 owner 权限更宽
  （`internal/scopes/rule_user_project_scope_requests.go:19-22`）。
- 参考：CCH 用 Key 登录后进入独立只读页 `/my-usage`，页面有额度、按日期统计与逐条日志，
  日志顶层字段隐藏用户、Key、供应商名称和错误详情（`src/app/[locale]/my-usage/page.tsx:38-79`、
  `src/actions/my-usage.ts:90-110`）；CCH 的额度与按模型统计会一并返回所属用户名下所有 Key 的
  聚合（`src/actions/my-usage.ts:337-360,1014-1049,1112-1121`）。本 topic 只取页面形态，范围与
  口径按下列决策。
- 业务场景（用户确认）：拿到 Key 的人自己能看到用了多少、花了多少、哪些请求失败，
  不需要管理员账号，也看不到别人的数据。
- 已确认决策：
  - D1 只做页面：新增用 Key 登录的独立只读用量页，不进入管理后台；页面背后的查询接口
    不作为对外契约，不写入用户文档的 API 说明。
  - D2 只看本 Key：统计、趋势、日志只含登录所用 Key 自身的请求；不汇总创建者名下的其他
    Key，也不汇总项目。
  - D3 内容：用量统计、按天趋势、逐条日志；不展示额度。
  - D4 可用范围：所有 `user` 与 `personal` 类型的 Key 默认可用，不设开关。
  - D5 登录保持：Key 只保存在当前标签页，同一标签页刷新后保持登录，关闭标签页或登出即结束
    页面登录状态（不吊销 Key）；页面每次查询携带该 Key 认证，后端不新增登录凭证类型。
  - D6 失败请求：日志列出本 Key 的全部请求并标出成功或失败；请求数分成功、失败两项。
    Token 与费用按已落库的用量记录计入，失败或取消的请求若留有用量记录也计入（用户确认，
    与上游实际消耗一致）。
  - D7 时间范围：预设今天、昨天、近 7 天、近 30 天、本月，另可自定义起止日期，跨度最长
    90 天；自然日边界使用系统设置中的时区。
  - D8 查询接口为独立 GraphQL 入口 `POST /self-service/v1/graphql`（独立 gqlgen 包，不改管理端与
    OpenAPI 的 schema），只注册 POST，不开 playground。
  - D9 页面地址 `/self-usage`，管理端登录页追加一行指向该页的链接。
  - D10 限流：同一 IP 每分钟认证失败 20 次后，该 IP 在窗口剩余时间内提交错误 Key 一律 429；正确 Key
    不受该计数影响，认证失败计数表已满时也照常放行（用户确认：避免伪造转发头锁死他人，轮换 IP 的爆破
    由 Key 长度抵御）。认证成功后每个 Key 每分钟最多 60 次查询，查询计数表另计。两张计数表各上限 10000，
    进程内计数，多实例不共享。
  - D11 只统计 `source=api` 的请求，不含 Playground 与测试请求。
  - D12 请求日志与管理端对齐：请求日志复用管理端请求列表的共享单元格组件，
    列依次为 ID（`#编号` + 请求原始状态徽章 + 流式 / 非流式徽章）、模型、Token（总计 / 输入 | 输出 /
    推理）、读缓存（数量与命中率）、写缓存（数量与写入率）、成本（悬浮明细见「请求成本明细悬浮」）、
    耗时（仅已完成请求；流式显示首字与总耗时，非流式显示总耗时）、创建时间；不再设单独的状态列与流式列。
    管理端专有列（渠道、客户端 IP、调用方、API 格式、透传与协议标记、详情入口）不出现。管理端请求列表
    对应列改用同一组件，显示不变。
  - D13 措辞：本页金额统一称「成本」（汇总卡、趋势、按模型统计、请求日志），与管理端请求列表一致；
    不改管理端与分析页文案。
- 规则：
  - R1 认证：只接受启用状态、所属项目为 active 的 `user` / `personal` Key；`service_account`、
    `noauth`、禁用或归档的 Key 拒绝，不回退到系统 noauth Key（现有 `WithAPIKeyConfig` 会回退，
    `internal/server/middleware/auth.go:36-42`，需专用认证入口，不改推理路由）；Key 的 IP 白名单
    照常生效。Key 只经 `Authorization: Bearer` 请求头传输，不进入 URL，日志不记录明文。
    用户被停用或删除时其 personal Key 随之禁用或归档（`internal/server/biz/user.go:227-231,626-629`），
    沿用该联动。
  - R2 隔离：后端以认证 Key 的 ID 作为所有查询的显式条件（即使查询走系统 bypass 也保留该条件），
    查询参数不接受 Key 的 ID、名称或明文；访问不属于本 Key 的请求按不存在处理。
  - R3 统计口径：
    - 时间锚点统一为请求创建时间（`requests.created_at`）：用量经 `request_id` 归属到所属请求，
      跨日完成的请求其用量计在请求创建日，保证统计、趋势与日志可对账。
    - 请求数按请求表每行一次，`completed` 计成功，`failed` 与 `canceled` 计失败，进行中的请求
      不计入；不与用量表连接计数（一次请求可有多条用量记录）。
    - Token（输入、输出、缓存读取、缓存写入、推理）与费用为该请求全部用量记录之和，
      不按请求最终状态过滤（D6）；缺价不影响 Token 统计。
    - 模型统一使用 `requests.model_id`，即 API Key 模型映射后的请求模型，不是客户端原始别名；
      不使用 `usage_logs.model_id`（上游实际模型）展示、分组或筛选。
  - R4 趋势：后端按系统时区的自然日分桶并补零，返回日历日期；前端不按浏览器时区重新分桶。
    展示请求数（成功、失败）、Token 与成本。
  - R5 日志：按请求创建时间倒序、同时间按 ID 倒序分页，默认每页 20 条，后端上限 100 条；列见 D12；
    时间按系统时区显示并标注时区；可按时间范围、模型与状态筛选（筛选仍为成功、失败、进行中三类，
    行内徽章显示请求原始状态）。不展示渠道、上游实际模型、请求与响应正文、错误详情。
  - R6 成本：按系统设置的币种格式显示。单条用量未定价不按 0 计入；汇总（每日、每模型、总计）无用量为 0，
    有用量但全部未定价为「—」，部分未定价时显示已知成本并标注未定价记录数；真实零价显示为 0。日志行按 D12
    与管理端一致：无用量记录时 Token、缓存与成本列为「-」，全部未定价时成本为「-」，部分未定价时显示已知成本，
    未定价记录数在成本悬浮中标注。
  - R7 页面：独立公开路由，不经管理端登录；提供登出；中英文界面。页面使用独立的 Key 认证状态、
    请求与错误处理：不附加管理端 JWT 与项目上下文，不清除或改写管理端登录（现有全局 401 处理会
    清除管理登录并跳转 `/sign-in`，`frontend/src/main.tsx:59-64`、`frontend/src/gql/graphql.ts:96-101,139-143`）；
    认证失败只清除本页 Key 并回到本页登录；根布局的管理端查询与命令菜单不在本页触发。Key 只存于
    本页的 sessionStorage 与内存，不进入管理端 `authStore`、localStorage 或 URL；登出或换 Key 时
    清除旧查询缓存。
  - R8 元数据：页面查询接口随结果提供系统币种与时区，不要求 `read_settings`，不暴露其他系统设置
    （管理端 `useGeneralSettings` 需要 `read_settings`，`frontend/src/features/system/data/system.ts:1128-1149`）。
  - R9 查询开销：时间跨度由后端校验（不超过 90 天）；过滤条件为 Key ID、项目 ID 与 `source=api`
    等值加 UTC 半开时间范围，时区换算只用于分桶；请求查询须命中 `requests_by_api_key_id_created_at`，
    用量经 `request_id` 关联（`usage_logs_by_request_id`）。
- 代码：新逻辑放在新文件：`internal/server/middleware/self_service_auth.go`（严格 Bearer、仅 user/personal、
  无 noauth 回退、IP 白名单）、`internal/server/middleware/self_service_rate_limit.go`（D10，进程内固定窗口，
  计数表上限 10000）、`internal/server/biz/self_usage.go`（按 Key、项目与 `source=api` 过滤后窄 bypass 查询；
  UTC 15 分钟桶按系统时区归日并补零）、`internal/server/gql/selfusage/`（独立 gqlgen 包，仅 POST）；
  前端 `frontend/src/routes/self-usage.tsx`、`frontend/src/features/self-usage/`（独立 fetch、sessionStorage、
  页面内 QueryClient）、`frontend/src/locales/{en,zh-CN}/selfUsage.json`。
  上游文件只做追加：`internal/server/server.go`（handler 构造器）、`internal/server/routes.go`（`/self-service`
  路由组，`Handlers` 字段因 gofmt 对齐整体缩进）、`internal/server/biz/fx_module.go`、`internal/server/static/embed.go`
  （API 前缀）、`frontend/src/routes/__root.tsx`（`/self-usage` 跳过标题同步、初始化守卫与命令菜单）、
  `frontend/src/features/auth/sign-in/index.tsx` 与 `frontend/src/locales/{en,zh-CN}/base.json`（登录页链接）、
  `frontend/vite.config.ts`（开发代理）、`frontend/src/routeTree.gen.ts`（Vite 插件生成）。
- 文档：`docs/{zh,en}/guides/self-usage.md`，并在 `docs/{zh,en}/index.md` 指南表格追加链接；不列内部查询接口。
- 迁移：无 schema migration、data migration 与缓存键变化；已生成 `internal/server/gql/selfusage/` 的 gqlgen 代码。
- 测试与 fixture：`internal/server/middleware/self_service_auth_test.go`（认证矩阵：缺失、非 Bearer、伪造、
  AllowNoAuth 开启、service_account、禁用 Key、归档项目、IP 白名单；失败超限后错误 Key 429 而正确 Key 放行，
  伪造转发头与失败计数表已满均不影响正确 Key）、`internal/server/middleware/self_service_rate_limit_test.go`
  （失败计数、Key 查询上限、窗口重置、计数表上限）、`internal/server/biz/self_usage_test.go`（隔离、多条用量、
  失败与取消用量、进行中请求、跨日归属、费用空值与部分未定价、补零、Asia/Kolkata 与 America/Los_Angeles 夏令时、
  参数校验、日志分页不加载请求与响应正文等大字段）、`internal/server/gql/selfusage/graphql_test.go`（经真实中间件链的
  401/403/429、GET 拒绝、BAD_USER_INPUT、alias 与 fragment 重复根字段在执行前拒绝）、
  `internal/server/static/embed_test.go`（`/self-service` 未知路径返回 JSON 404）、
  `frontend/src/features/self-usage/{date-range,cost}.test.mjs`（时区与夏令时的日期预设、费用展示）；无新增 fixture。
  MySQL 与 PostgreSQL 的分桶表达式未在真实数据库上运行验证。
- 同步上游注意：与上游 OpenAPI `apiKeyQuotaUsages` 功能不重叠，不修改其权限；新路由组在
  `internal/server/routes.go` 追加。上游 PR #2510 重做管理端分析页，本页不复用管理端分析组件，
  避免交叉冲突。

### 请求筛选与逐次诊断

[请求列表与逐次诊断维护记录（中文）](zh/development/request-log-diagnostics.md)和[英文版](en/development/request-log-diagnostics.md) 包含请求列表加载与刷新优化、筛选与权限、渠道会话标记和历史升级记录。

### 请求成本明细悬浮

- 本地费用统一（2026-11-09，未发布）：列表、详情及轮询改读请求全部已保存用量的 `usageSummary`，保留各笔历史分项，不再只取一条；同页批量读取，1／50 行实际 GraphQL 均为 4 次数据库读取。归档后不伪造已删价格和细分缓存，缺价不变为零；费用预览不能将单次执行估值冒充多笔请求合计。自助页共用缓存单元同步适配，状态码采用明确胜者或历史最终渠道，后发失败不覆盖成功结果。验证见[本轮费用记录](../.agent/summary/fork4-cost-implementation-20261109.md)。
- 状态：已实现。提交：`1c5509ae`（`feat(requests): 请求成本明细悬浮并对齐自助页请求日志`）、`b61412dc`
  （`fix(requests): 成本悬浮始终显示倍率`）、`e28ec340`（`fix(requests): 成本悬浮基础合计与倍率行对齐`）。
- 动机：管理端请求列表「成本」列与自助用量页请求日志只显示合计
  （`frontend/src/features/requests/components/requests-columns.tsx:521-542`、
  `frontend/src/features/self-usage/index.tsx:464-466`），看不出由哪几项、按什么单价、是否乘了倍率构成；
  分项只在请求详情页展示，且不含单价与倍率
  （`frontend/src/features/requests/components/request-detail-content.tsx:465-569`）。
- 参考：CCH 请求日志「成本」列悬浮「计费详情」：输入、输出、缓存写（5m / 1h）、缓存读逐项列出落库金额，
  每项下方按「金额 × 1,000,000 ÷ Token 数」折算每百万 Token 单价；倍率不为 1 时先列基础合计与各倍率，
  再以删除线基础合计对比最终合计
  （`src/app/[locale]/dashboard/logs/_components/virtualized-logs-table.tsx:318-425,564-649`）。
  CCH `/my-usage` 复用同一表格，但后端置空分项与倍率，悬浮只剩合计（`src/actions/my-usage.ts:87-109,781-813`）；
  本 topic 按用户决定对 Key 持有者展示与管理端相同的内容。
- 已确认决策：
  - D1 范围：管理端请求列表与自助用量页请求日志的「成本」列，两处使用同一悬浮组件。请求详情页、
    用量日志页、自助页汇总卡、趋势与按模型统计不在本 topic。
  - D2 管理端内容：分项、折算单价、阶梯与倍率。
  - D3 自助页内容：与管理端完全一致，含基础合计与倍率（用户确认，不采用 CCH 的隐藏做法）。
  - D4 行结构对齐：已定价的悬浮一律依次列分项、基础合计、倍率、合计，不因倍率取值增减行；1 倍也显示基础合计与
    「×1」。合计行只显示最终金额，无删除线基础合计。自助页合并记录的倍率不一致时倍率显示「混合」。
- 规则：
  - R1 分项来源：只读已落库的 `usage_logs.cost_items`，不按当前价格重算。顺序为输入、输出、读缓存、
    写缓存（有 5m / 1h 变体时分行标注）、其他项（显示项目代码原名）；只列数量或金额大于 0 的项。
  - R2 每项显示 Token 数、金额（系统币种，6 位小数）与折算单价（金额 × 1,000,000 ÷ 数量，每百万 Token，
    保留 2 至 6 位小数，使 0.0028 这类低单价不被舍为 0；数量为 0 时不显示单价）；`tierBreakdown` 多于一段时
    逐段列出区间上限、数量与金额。
  - R3 倍率：取用量记录 `cost_price_reference_id` 对应价格版本（`channel_model_price_versions.reference_id`）
    的 `price.multiplier`，缺省按 1。无价格引用（引用上线前的记录）或价格版本已不存在时同样按 1：计费当时不存在倍率，
    实际按 1 倍计费；代码只归档、不删除价格版本。未定价记录（`total_cost` 为空）不返回倍率。基础合计 = 合计 ÷ 倍率，
    1 倍时与合计相同；各项金额为已含倍率的落库金额。倍率为 0 时落库金额全为 0，无法反推基础合计，显示「-」。
  - R4 合计：悬浮末行合计与单元格数值一致。合计为空（未定价）的单元格显示「-」且无悬浮；自助页部分
    未定价时悬浮末尾标注未定价记录数。
  - R5 多条用量记录：管理端列表沿用上游只取第一条用量记录（`usageLogs(first: 1)`）；自助页一行汇总该请求
    全部用量记录，分项按项目代码与变体合并数量和金额；各已定价记录倍率一致时列该倍率，不一致时倍率显示「混合」
    （`SelfUsageRequest.costMultiplierMixed`），基础合计显示「-」。
  - R6 可见性：管理端倍率随用量记录一并返回，可见成本即可见倍率，不额外要求渠道读取权限；自助页沿用
    「API Key 自助用量页」R2 的 Key 隔离。
- 代码：
  - 前端共享组件：`frontend/src/components/request-usage-cells.tsx`（ID、Token、读写缓存、成本悬浮、耗时单元格）、
    `frontend/src/components/request-usage-cost-breakdown.ts`（悬浮行构建）。
  - 管理端：`frontend/src/features/requests/components/requests-columns.tsx`（对应列的 cell 改用共享组件，列定义不变）、
    `frontend/src/features/requests/data/{requests.ts,usage-logs-schema.ts}`（列表与详情查询追加 `costItems`、
    `costPriceMultiplier`）、`frontend/src/locales/{en,zh-CN}/requests.json`（`requests.costBreakdown.*`）。
  - 管理端 GraphQL：`internal/server/gql/cost.graphql`（`CostItem.promptWriteCacheVariantCode`）、
    `internal/server/gql/cost.resolvers.go`、新增 `internal/server/gql/usage_cost.graphql` 与 `usage_cost.resolvers.go`
    （`UsageLog.costPriceMultiplier`）、`internal/server/gql/usage_price_loader.go`（单次 GraphQL 操作内按 reference_id
    批量查价格版本；共享查询使用操作上下文，单个字段的上下文只约束自身等待，查询失败不缓存）、
    `internal/server/biz/usage_price_multiplier.go`（窄 bypass 查询价格版本）；上游文件追加：
    `internal/server/gql/gqlgen.yml`（schema 列表）、`internal/server/gql/graphql.go`（`AroundOperations` 注入 loader）。
  - 自助页：`internal/server/biz/self_usage_cost.go`（本页请求的分项合并与倍率判定）、`internal/server/biz/self_usage.go`、
    `internal/server/gql/selfusage/{selfusage.graphql,resolver.go}`、`frontend/src/features/self-usage/{api.ts,index.tsx}`、
    `frontend/src/locales/{en,zh-CN}/selfUsage.json`、`docs/{zh,en}/guides/self-usage.md`。
- 迁移：无 schema migration、data migration 与缓存键变化；已重新生成 `internal/server/gql` 与
  `internal/server/gql/selfusage` 的 gqlgen 代码。
- 测试：`internal/server/biz/self_usage_test.go`（多条用量记录分项合并、倍率一致 / 不一致为混合 / 版本缺失按 1 参与判定、
  无引用按 1、未定价记录不参与倍率判定、其他 Key 的用量不出现）、`internal/server/gql/usage_cost_test.go`（历史价格版本
  倍率、无引用与版本缺失返回 1、未定价返回 null、同批多行只发一次版本查询且同操作内不重复查询、一个字段取消不影响
  同批其他字段、未设变体返回 null；批次窗口由测试手动关闭，不依赖调度时机）、
  `frontend/src/components/request-usage-cost-breakdown.test.mjs`（排序与零值跳过、折算单价、倍率 1 / 2 / 0.5 的
  基础合计、倍率 0 与混合无基础合计、阶梯）。
- 同步上游注意：上游若调整请求列表的 Token、缓存、成本、耗时列或 `CostItem` 类型，需同步到共享组件与
  `cost.graphql`；`graphql.go` 的 `AroundOperations` 注入与上游已有的操作钩子并列。

### 渠道强制 1 小时提示缓存

- 状态：已实现。提交：`bb25b45a`（`feat(channels): 渠道强制 1 小时提示缓存`）、`6c9c764d`
  （`fix(requests): 1 小时缓存标志改为以计费为准`）。
- 依赖：计费依赖「模型权威定价与全量阶梯」中的 Anthropic 官方目录一小时写缓存价，
  或手动配置的 `one_hour` 变体；未配置时，一小时写入按写缓存基础价计费。
- 动机：人与 agent 协作时，多个会话等待用户回复、或用户离开片刻，请求间隔常超过 5 分钟，5 分钟缓存过期后需按
  1.25× 重写全量前缀；1 小时缓存可命中并按 0.1× 计费。按当前用法，与用户对接的是 Claude 系模型，连续运行的
  子代理是 GPT，前者更容易遇到。AxonHub 目前原样转发客户端 TTL，自己补的断点不带 TTL（即 5 分钟，
  `llm/transformer/anthropic/ensure_cache_control.go:130-133`），没有任何强制 TTL 的配置。
- 参考：CCH 在 Key 与供应商上配置 `cacheTtlPreference`（`inherit` / `5m` / `1h`，Key 优先），只改写客户端已有的
  `system[]` 与 `messages[].content[]` 顶层 `ephemeral` 断点，不改 `tools`、顶层 `cache_control` 与 `tool_result`
  内嵌断点（`src/app/v1/_lib/proxy/forwarder.ts:774-850,3527-3538`）；1h 时补 `extended-cache-ttl-2025-04-11`
  beta 头（`forwarder.ts:852-863,8828-8833`）。响应只有写入总数、没有 5m / 1h 分档时，按请求偏好把总数计为 1h
  （`src/app/v1/_lib/proxy/response-handler.ts:6468-6485`），另有供应商级计费互换开关 `swapCacheTtlBilling`
  （`response-handler.ts:6444-6451`）。本 topic 不照搬后两者。
- 已确认决策：
  - D1 配置位置：只在渠道上配置，按上游是否支持 1 小时缓存开启；不在 API Key 上配置。
  - D2 强制方式：开关式，开启后全部断点改为 1h，只延长不降级；不提供「强制 5m」。
  - D3 AxonHub 自己补的断点在开启时同样为 1h。
  - D4 不补 `anthropic-beta` 头（官方文档已不要求）；中转站需要时用渠道已有的请求头覆盖自行添加。
  - D5 计费只按上游响应中的真实字段决定，不按请求的 TTL 推断，也不比较请求与响应的 TTL、不告警。
  - D6 不做计费互换。
  - D7 请求日志标记：在请求列表模型列「出站协议」「透传」图标之后加「1 小时缓存」图标，始终显示、否时灰色；请求
    详情的「用量」卡片标题旁加「1 小时缓存」徽章，仅为是时显示。标记与计费同源，与渠道开关无关。
- 规则：
  - R1 生效条件：渠道开启本开关，且请求以 Anthropic Messages 格式发往该渠道，包括由其他入站格式转换而来的请求
    与原样透传的请求体；其他出站格式不改。未开启的渠道行为不变。
  - R2 改写范围：请求中所有 `type` 为 `ephemeral` 的 `cache_control` 均设为 `ttl: "1h"`，覆盖 `tools`、`system`、
    `messages` 内容块（含 `tool_result` 内嵌内容）与顶层 `cache_control`（自动缓存）。只改已有断点的 TTL，
    不为此新增断点；客户端未使用提示缓存的请求不变。全部断点统一为 1h，满足「长 TTL 必须排在短 TTL 之前」。
  - R3 计费：写缓存 Token 按响应中的 5m / 1h 分档分别计价；响应只有写入总数、没有分档时，沿用现有逻辑按写缓存
    基础价计价（`internal/server/biz/cost_calc.go:211-241`），不因渠道开启本开关而改按 1h 计。
  - R4 标记判定：该请求任一条用量记录的 1 小时写缓存 Token（`prompt_write_cached_tokens_1h`）大于 0 为是，否则为否，
    与计费使用同一个字段，不另存标记。一个请求可能有多条用量记录（非流式响应先写用量、再做空响应检测与入站转换，
    失败后重试，`llm/pipeline/non_streaming.go:47-59`），用量记录不带执行 ID，无法归属到具体执行卡片，因此详情按
    请求显示一次。历史请求按已有用量记录直接显示，无需回填。只读 1 小时缓存、没有新写入的请求为否（上游读缓存不分 TTL）。
- 代码：`internal/objects/channel.go`（`ChannelSettings.ForceOneHourPromptCache`，JSON `forceOneHourPromptCache`）、
  `internal/server/gql/axonhub.graphql`（`ChannelSettings` 与 `ChannelSettingsInput` 追加字段，已重新生成）、
  新增 `internal/server/orchestrator/prompt_cache_ttl.go`（出站原始请求中间件：按 gjson 定位 R2 所列断点，只用 sjson
  改写 `ttl`，其余字节不变；先复制请求体，不改动重试共享的底层数组）、
  `internal/server/orchestrator/orchestrator.go`（中间件插在请求体透传之后、渠道请求体覆盖之前，覆盖操作仍最终生效）；前端
  `frontend/src/features/channels/{data/schema.ts,data/channels.ts,utils/merge.ts,components/channels-action-dialog.tsx}`
  （渠道编辑对话框「透传」下方的复选框）、`frontend/src/locales/{en,zh-CN}/channels.json`、
  `frontend/src/features/requests/{data/requests.ts,data/schema.ts,components/requests-columns.tsx,components/request-detail-content.tsx}`
  （列表与详情各加一个按 `promptWriteCachedTokens1hGT: 0` 过滤的用量计数查询；模型列第三个图标与用量卡片徽章）、
  `frontend/src/locales/{en,zh-CN}/requests.json`；
  `docs/{zh,en}/guides/channel-management.md`、`docs/{zh,en}/guides/cost-tracking.md`。
- 迁移：无 data migration 与缓存键变化；渠道设置随 settings JSON 保存。`v1.0.0-beta10-fork.3` 曾发布
  `request_executions.one_hour_prompt_cache` 列，现已从 schema 删除，Ent 自动迁移（`WithDropColumn(true)`）会删列。
- 测试：`internal/server/orchestrator/prompt_cache_ttl_test.go`（各位置断点改为 1h 且其余字节不变、非 ephemeral 与
  非断点位置不动、关闭 / 非 Anthropic 格式 / 无断点 / 字符串 system / 非法 JSON 原样返回、不改动重试共享的请求体）。
- 同步上游注意：上游若调整出站中间件顺序或 Anthropic 缓存断点处理（`ensure_cache_control.go`），需确认本中间件仍在
  请求体透传之后、覆盖之前执行。上游若改用量记录的 1 小时写缓存字段，需同步请求日志标记的判定。

### 模型详情分析

- 查询取消（未发布）：分析页的 8 个取数钩子传递取消信号，离开页面或更换筛选不再继续等待旧请求；不改变聚合统计含义。候选与详情各自按交互回收缓存，生产规模下聚合耗时未压测。实现为 `frontend/src/features/analytics/data/analytics.ts`，记录见[追加验收](../.agent/summary/request-followup-verification-20261101.md)。

- 行为：仪表盘以模型为汇总项，以实际请求渠道为明细项，按费用排名且默认全部收起；
  支持按渠道标签筛选。
- 指标：请求数、费用、Token 数、费用/Mtok、成功率、缓存命中率、平均 TTFB 和
  平均输出速度；缓存命中率按缓存输入 Token 占输入 Token 的百分比计算，输入 Token
  为零时显示 0%。
- 输出速度口径：输出 Token 只取 `completion_tokens`（其中已含 reasoning 与 audio），
  与上游 beta8 起（`92f81b32`）的仪表盘吞吐一致，不重复累计 reasoning 与 audio。
- 列顺序：排名、模型/渠道、请求数、Token 数、成功率、缓存命中率、平均 TTFB、
  平均输出速度、费用/Mtok、费用；表格不重复显示内部标题。
- 排序：默认按费用降序。除排名外，各列通过无边框列头按钮在降序、升序和无序间
  切换；进入无序时恢复费用降序。排序同时作用于模型和各自的渠道明细，排名按当前
  顺序重算，模型的展开状态不随排序改变。
- 重试语义：`request_executions` 中每次 `completed` 或 `failed` 执行均视为一次实际请求，
  包括渠道内和渠道间重试；失败执行计入请求数和成功率，费用与 Token 来自成功用量。
- 日期：支持今天、昨天、本周、本月和全部时间；自然日边界使用系统设置中的时区。
- 提交：`7415d058`（`feat(analytics): 新增模型详情分析`）；
  `62011e01`（输出速度口径对齐上游）。
- 代码：`frontend/src/features/analytics/`、`internal/server/gql/analytics.graphql`、
  `internal/server/gql/analytics_helpers.go`。
- 迁移：无。
- 测试与 fixture：`internal/server/gql/analytics_helpers_test.go`、
  `frontend/src/features/analytics-date-range.test.mjs`、
  `scripts/e2e/fixtures/model-analytics.sql`。

### 生图渠道拆分

- 行为：`ChannelSettings.primaryApiFormat` 标记渠道主用途（JSON 列）。新建/编辑对话框对
  默认端点含 `openai/image_generation` 的供应商增加「OpenAI (图像生成)」选项，选中后
  类型仍为供应商基类型，写入 `settings.primaryApiFormat=openai/image_generation`。
  带该标记的渠道在 tab 中单独成组「<供应商> · 生图」（组 key `<provider>:image`），
  徽章追加同一后缀；供应商普通 tab 以 `excludePrimaryApiFormat` 排除生图渠道。
  渠道测试（含单 key 与批量 key）对该标记改发一次 1024x1024、`quality=low`、`n=1`
  的图像生成请求且不走流式，成功判定为响应至少含一张图。已有生图渠道需编辑一次
  并改选该 API 格式后才会分组与改测。
- 边界：该标记不影响路由，渠道仍按默认端点同时承接 `image_edit` /
  `image_variation`。选中该格式后切换供应商时，类型须由
  `getBaseChannelTypeForProvider` 推导，`getChannelTypeForApiFormat` 对图像格式恒为
  undefined，否则表单 `type` 与 baseURL 停在上一家。`excludePrimaryApiFormat`
  谓词必须兼容 `settings` 中不存在该键的旧行，否则普通渠道会被一起滤掉。
  生图测试耗时常超过后台请求的 30 秒上限，测试入口改以 `server.channel_test_timeout`
  为界，见「渠道测试受后台请求超时限制」。
  `countChannelsByType` 改为按 `(type, 是否生图)` 在内存中计数并返回
  `primaryApiFormat`，供分组函数拆组。
- 明确不做：不移除任何现有 API 格式选项（含 Anthropic Messages），不新增渠道类型，
  不改路由与端点解析。`codex` 虽有图像默认端点，但其对话框隐藏 API 格式选择器，
  未加入可选供应商。
- 依赖：建立在「渠道 tab 按供应商聚合」之上。
- 上游 beta10 适配：`getApiFormatsForProvider` 上游已委托给 `protocol-options.ts`，
  fork 只在 `config_providers.ts` 的包装层追加生图格式，不改上游文件。渠道测试的
  `marshalChannelTestBody` 接受上游新增的 `responsesWebSocket` 参数；`testSingleKey`
  同时保留 fork 的 `ch *biz.Channel` 与上游的 `responsesWebSocket`。编辑对话框的
  `settingsPatch` 与新建时 `mergeChannelSettingsForUpdate` 的参数中保留
  `primaryApiFormat`。
- 列表与编辑一致性：`CHANNEL_QUERY_LIST_NODE_BASE_SELECTION` 包含 `settings { primaryApiFormat }`，
  供列表徽章与分组读取；编辑初始化、`initialRow` 同步与打开时重置统一使用
  `getInitialApiFormatForRow`，正确回显图像格式，保存时保留生图标记。
- 提交：`d6d17d00`（`feat(channels): 拆分生图渠道`）；`7fdbd2ae`（合入 beta10 时重接）；
  `e18cc308`（补回列表字段与编辑同步）。
- 代码：`internal/objects/channel.go`、`internal/server/gql/axonhub.graphql`、
  `internal/server/gql/axonhub.resolvers.go`、`internal/server/biz/channel_query.go`、
  `internal/server/orchestrator/tester.go`、
  `frontend/src/features/channels/utils/group-channel-types.ts`、
  `frontend/src/features/channels/components/channels-type-tabs.tsx`、
  `frontend/src/features/channels/index.tsx`、
  `frontend/src/features/channels/components/channels-action-dialog.tsx`、
  `frontend/src/features/channels/components/channels-columns.tsx`、
  `frontend/src/features/channels/data/config_channels.ts`、
  `frontend/src/features/channels/data/config_providers.ts`。
- 迁移：无。
- 测试与 fixture：`frontend/src/features/channels/group-channel-types.test.mjs`、
  `internal/server/orchestrator/tester_test.go`、
  `internal/server/biz/channel_query_test.go`、
  `scripts/e2e/fixtures/channel-groups.sql`。

### GitHub 独立发布与两层上游追溯

- [部署后主机治理](zh/development/release.md#验收后回收本机旧镜像)由 `scripts/maintenance/compose_disk.py` 和 `scripts/maintenance/compose/` 执行。合并时核对部署目录锁、验收收据、固定镜像标签与摘要、运行和停止容器保护以及快照隔离。发布流程测试包含 `scripts/maintenance/test_compose_disk.py`。主机任务与应用定时清理独立，无数据库迁移。

- 最新正式版和产物核验结果见[台账顶部](#fork-维护台账)。各环境的部署进度以运维记录为准。以下保留历史版本信息，包括 [beta12-fork.4 发布与更新记录](#beta12-fork4-正式发布与双机更新2026-11-09)。

- 第三版发布（2026-11-08）：[`v1.0.0-beta12-fork.3`](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta12-fork.3)，源码 `8f984fe5a53861a4a8a2c15133112955fff8a7f3`；沿用 looplj beta12 与 ChouUn 继承来源，`prerelease=false`、`publishBinaries=false`，新加坡时间 19:17:28 正式发布并设为最新版本。[本版更新日志](../.github/release-notes.md)说明新增字段、索引、幂等回填与回退限制。
  同提交 [Test 42474088065](https://github.com/Syh1906/axon-hub/actions/runs/42474088065)、[Build 42474088206](https://github.com/Syh1906/axon-hub/actions/runs/42474088206)、[Lint 42474088158](https://github.com/Syh1906/axon-hub/actions/runs/42474088158)、[Govulncheck 42474088134](https://github.com/Syh1906/axon-hub/actions/runs/42474088134) 均成功。[精简发布 42474580388](https://github.com/Syh1906/axon-hub/actions/runs/42474580388)复用该 Test，完成双架构构建、合成和临时 PostgreSQL 启动检查。唯一附件 release.json 为 847 字节，SHA-256 `68ef9f4b0c59ff2dbb85c52ccd3acde0195573d79e122d4f67b844107a4728a1` 与下载内容一致。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:7ecabb6e7f5f41640d6e26eb865958c3f7034ec910a90bceb2a2793c644f4d35` 已核对 linux/amd64、linux/arm64。云悠 19:28:18、泉哥 19:38:09（Asia/Singapore）依次完成业务验收和配置副本清理；应用重建及健康等待为 6.359／44.840 秒，不等于逐请求中断实测。两台 PostgreSQL 字段、索引和迁移版本正确，配置对象编号集合与抽查原记录保持；应用资源、环境、挂载及其他容器未变。
  昨日统计本次分别约 184／703ms 收到响应，名称本地筛选均新增 0 次统计请求；速度按完整耗时显示，真实取消记录正确折叠、展开并保留错误详情。两台页面无相关控制台错误。没有创建数据库备份，本轮配置副本分别 17898／17913 字节已删除；旧 fork.2 镜像暂留，每台 Docker 报告 59384583 字节，不据此推算可释放空间。未进行收费推理、真实账单、长期并发或 MySQL 实库升级验证；完整证据与命令见[发布记录](../.agent/summary/release-beta12-fork3-20261108.md)。

- beta12 合并后首版（2026-11-07）：[v1.0.0-beta12-fork.1](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta12-fork.1) 已正式发布并设为最新版本，源码 `aed80ce3e4f70cc175e764357e899462b525ebe4`，`prerelease=false`、`publishBinaries=false`。原始上游 looplj beta12 与 ChouUn 继承历史分别追溯；从此基线使用 beta12-fork.N。
  同提交 [Test 42380791504](https://github.com/Syh1906/axon-hub/actions/runs/42380791504)、[Build 42380791474](https://github.com/Syh1906/axon-hub/actions/runs/42380791474)、[Lint 42380791461](https://github.com/Syh1906/axon-hub/actions/runs/42380791461)、[Govulncheck 42380791457](https://github.com/Syh1906/axon-hub/actions/runs/42380791457) 全部成功。[发布 42381370751](https://github.com/Syh1906/axon-hub/actions/runs/42381370751) 完成两架构构建、多架构合成和临时 PostgreSQL 17 启动／版本检查。唯一附件 release.json，SHA-256 `0251295d39abd82712cdc701cb0f5aab5db65b1847add02b2d564ccffe1761d4`，下载与附件摘要一致。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:c3a712901cd771b42c0b550c89810aee17c8a6a71f72eba5968a83d0693e8849`；OCI 索引已验证 linux/amd64 与 linux/arm64。首轮 CI 暴露 zstd 依赖漏洞、独立 schema 工具依赖不同步、整体截止时间取消竞态及新测试格式遗漏，均在发 tag 前修复；本地定向回归及独立复核通过，最终以以上同一提交四项检查为依据，不能把先前局部验收描述为完整发布预检。
  云悠 22:35:38、泉哥 22:38:59（Asia/Singapore）依次完成部署。应用重建及健康等待分别 6.317／36.619 秒，不是逐请求中断时长。内外健康、完整版本／提交、首页 JS/CSS、初始化、匿名模型接口401、metrics404、OPTIONS204符合预期；启动错误仅各两条本次匿名鉴权检查。应用环境／资源／挂载／代理指纹保持，数据库及其他容器身份与启动时间不变。
  数据库系统版本升至 beta12-fork.1；7个新增请求／执行字段齐全，渠道／模型／项目／Key编号集合前后一致。此次含schema升级与配额兼容转换，不改历史migration。未创建数据库备份，不能把切回旧镜像当完整回退；未做收费推理、真实账单、全量业务或长期负载验收，94项既有类型诊断与缓存完整证据待办仍保留。
  按用户最新要求，本轮七份配置／元数据副本（云悠13601、泉哥13619字节）保留待用户删除；旧正式镜像未删除。两台本地私有运维台账、远端release.json／deployment.json／snapshot.json及升级收据已同步；临时目录清单见[本轮记录](../.agent/summary/release-beta12-fork1-20261107.md)。本地演示服务已关闭、Docker保持关闭，既有被审批拒绝的临时目录不绕过删除。

- 第十九版发布（2026-11-07）：版本 `v1.0.0-beta10-fork.7.syh.19`，源码 `65364d30d7f466cf54606492964e60d42fbecc3c`。包含官方 Codex 快照与继承覆盖、推理档位选源，以及 .syh.18 后已提交的缓存计费、加载性能、日志精度和加密续聊修复；两层上游不变，无新增 schema/data migration。`prerelease=false`、`publishBinaries=false`。
  同提交 [Test 42335457875](https://github.com/Syh1906/axon-hub/actions/runs/42335457875)、[Build 42335458015](https://github.com/Syh1906/axon-hub/actions/runs/42335458015)、[Lint 42335457726](https://github.com/Syh1906/axon-hub/actions/runs/42335457726) 全部成功。[精简发布 42335917914](https://github.com/Syh1906/axon-hub/actions/runs/42335917914) 完成双架构镜像及临时 PostgreSQL 启动检查；[正式版本](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.19) 已设为最新，唯一附件为 release.json，SHA-256 `98b62ad0f1ffdbad347a983890979cede534f74cf624e18f35a3006fcdf40315`。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:dac7e542b270850011e84e01abb46292761c17ad22158712b5a029ac8f8615f5`。云悠 12:02:53、泉哥 12:07:53（新加坡时间）依次通过部署验收，重建及健康等待分别 6.506 秒、17.131 秒，不等同逐请求中断时间。内外健康、版本和源码、首页 JS/CSS、初始化、匿名 401、metrics 404 及 OPTIONS 204（Allow-Origin 为 `*`）符合预期；数据库和其他容器未重建，应用资源、环境、挂载及代理摘要保持。
  双机原生 CLI 0.167.0-alpha.3.2 认证目录解析通过：Sol／Terra／Astra 至 Ultra，Luna／Review 至 Max，DeepSeek 两款保持 low／high／max。云悠 Terra 管理预览保留完整渠道资料，泉哥 Terra／Luna 使用官方来源；五个 Codex 模型继续自动模式，DeepSeek 保留 0.166.0 固定定义，上下文保持，不固化预览、不修改路由及渠道启停。
  未备份数据库；本轮七份临时配置／元数据副本分别 14800、14817 字节，已按归属及摘要校验后删除，保留 `.syh.18` 正式镜像。启动检查及随后最多 500 行日志窗口仅见本轮两条预期匿名 401。未发送收费推理、未做真实供应商账单、全量业务或全站性能验收；性能阶段原有未验项继续保留。详细证据见[发布与双机验收记录](../.agent/summary/release-syh19-20261107.md)。

- 第十八版发布（2026-11-05）：版本 `v1.0.0-beta10-fork.7.syh.18`，源码 `99b0d23273a97db8a0f8badacd1fd9882a03d09b`。纳入文字／图片输入分项计费、Key／分组用量统一入口、分组日志 GraphQL 422 修复及渠道内置生图权限。两层上游不变，`publishBinaries=false`、`prerelease=false`。
  同提交 [Test 41982063432](https://github.com/Syh1906/axon-hub/actions/runs/41982063432)、[Build 41982063266](https://github.com/Syh1906/axon-hub/actions/runs/41982063266)、[Lint 41982063301](https://github.com/Syh1906/axon-hub/actions/runs/41982063301) 全部成功。[发布任务 41982715472](https://github.com/Syh1906/axon-hub/actions/runs/41982715472) 复用 Test，双架构构建、合成和临时 PostgreSQL 启动检查通过；新加坡时间 14:52:44 正式发布并设为最新版本。唯一附件 [release.json](../output/implementation/release-syh18-20261105/release.json) 为 707 字节，SHA-256 `0fc164441005ffc16383b2d887f28dcf663d1dcdba7136e7f2d7cebf41c1ee7f` 与 GitHub 一致。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:81c40c9468cf59e49969da0bb1356e4845f10dd927d27c8ddcafedd81a1c2d11`。云悠 14:57:41、泉哥 15:00:28（新加坡时间）依次通过部署验收：内外网健康／版本／源码、首页 JS/CSS、初始化及匿名鉴权正确；数据库与其他应用容器未重建，应用资源／环境／挂载和代理摘要不变。重建及等待健康分别为 36.34 秒、29.333 秒，不等同逐请求中断时长。
  两台 `usage_logs` 均自动新增四个可空 bigint 分项字段，无默认值；各抽查五条旧记录的金额、Token 与费用项不变，分项仍为 NULL。无新增 data migration。没有数据库备份；本轮七份配置／部署记录副本分别 13448、13467 字节，已校验归属和摘要后删除。最近旧版 `.syh.17` 镜像暂留。旧版不理解新价格及工具权限，不能保证业务兼容回退。
  启动错误仅为本轮匿名验收触发的预期 401。OPTIONS 返回 200，但没有 Allow-Origin，跨域未确认；未进行收费推理、真实供应商账单或登录后的全量业务验收，MySQL 升级仍未测。

- 第十七版发布（2026-11-04）：版本 `v1.0.0-beta10-fork.7.syh.17`，正式源码 `5b47dd71706a91c8fb492d94621daddf9c0cbdfb`。包含 Ultra 目录继承与最终限制核对、手动目录随关联生效、跨聊天工具输出身份和续聊类型保留、实际派发渠道会话标记及思考档位配色。相对 `.syh.16` 无 schema/data migration；工作区分组用量 GraphQL 修改未纳入。
  同提交 [Test 41784330449](https://github.com/Syh1906/axon-hub/actions/runs/41784330449)、[Build 41784330442](https://github.com/Syh1906/axon-hub/actions/runs/41784330442)、[Lint 41784330625](https://github.com/Syh1906/axon-hub/actions/runs/41784330625) 均通过。[发布任务 41784902432](https://github.com/Syh1906/axon-hub/actions/runs/41784902432) 复用该 Test，双架构镜像、合成及临时 PostgreSQL 启动检查通过；`publishBinaries=false`，二进制包步骤跳过。新加坡时间 `14:27:42` [正式发布](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.17)并设为最新版本。唯一附件 [release.json](../output/implementation/release-syh17-20261104/release.json) 为707字节，SHA-256 `c5ff99f4757271464c5c62efadb0c501443c23a4ef374159a2a17e7f66cd3850` 与GitHub一致，两层上游和源码均核对通过。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:1f21bd2d04a07947748539c1c110accf1bd441e2b1ee0dda97d41ca1161ed605`。云悠 `14:31:33`、泉哥 `14:34:51`（新加坡时间）依次完成部署验收：内外网健康／版本／源码、首页 JS/CSS、初始化与匿名权限均正确。仅更新应用镜像，环境、资源、挂载及其他容器未变；未备份数据库，四份临时配置副本逐台核对归属及摘要后删除，旧正式镜像保留。重建及健康等待分别为12.181秒、24.047秒，不等同逐请求中断时间。部署收据的清单和健康记录同步到本版。
  本机 Codex `0.166.0-alpha.6` 对云悠执行 `model/list(refresh=true)`：升级前 Astra 最高 Max，升级后及双机更新后均返回 `low/medium/high/xhigh/max/ultra`，Sol 同样保留 Ultra。检查窗口内两台仅有匿名验收触发的预期401错误，无启动／迁移失败。没有主动发送收费推理；完整多代理执行、生产跨聊天投递后续轮次及长期负载未在本轮验证。

- 第十六版发布（2026-11-04）：版本 `v1.0.0-beta10-fork.7.syh.16`，正式源码 `781c245425b6919a0830dd667d92b2605b2d8f01`。包含完整历史续聊切换、Codex 目录版本兼容、错误响应／上游重试／冷却和执行归属回收。`budget_charges` 自动新增 `owner_token`、`owner_expires_at` 两个可空字段，无新增 data migration；未纳入工作区分组用量 GraphQL 改动。
  同提交 [Test 41696722056](https://github.com/Syh1906/axon-hub/actions/runs/41696722056)、[Lint 41696721986](https://github.com/Syh1906/axon-hub/actions/runs/41696721986)、[Build 41696721556](https://github.com/Syh1906/axon-hub/actions/runs/41696721556) 全部通过；[发布任务 41697710002](https://github.com/Syh1906/axon-hub/actions/runs/41697710002) 的双架构镜像、合成与临时 PostgreSQL 启动检查全部通过。新加坡时间 `02:59:05` [正式发布](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.16)并设为最新版本，唯一附件 [release.json](../output/implementation/release-syh16-20261104/release.json) 为707字节，SHA-256 `a231eb8656a4ef9a8e8955cb952156b03e04ebf8784d52d74da4cfe2577a2271` 与GitHub一致。之前未公开的发布因追加续聊修复取消，经核实无Release及部署引用后沿用编号，没有改动已发布tag。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:60921933dca6f873b4c9f93525ed09152423c2b1e76bbcff9cedcd379a3adf88`。云悠 `03:00:09`、泉哥 `03:01:12`（新加坡时间）依次验收通过：内外网健康／版本／源码、首页资源、匿名权限、新列均正确，数据库及其他容器、挂载和资源限制保持不变。只修改镜像变量，未备份数据库，本轮四份临时配置副本已按归属和摘要校验删除，保留旧正式镜像及非敏感收据。
  泉哥短窗口观察到新版本3条预算记录全部带执行归属证据，2条已释放、1条仍在途；云悠该窗口无新增预算记录。此观察不证明生产跨供应商密文、真实计费、高并发或任意旧客户端均兼容。完整历史可换路但上游仍可能拒绝不兼容密文；原供应方空白／内部断流根因未被本版消除。实现、分批验证、命令和部署收据见[本轮记录](../.agent/summary/continuation-fallback-progress-20261104.md)。

- 第十五版发布（2026-11-03）：版本 `v1.0.0-beta10-fork.7.syh.15`，包含续聊来源一致性、业务拒绝登记、独立复审补齐及密钥永久删除功能；正式源码 `910246cf35b888b93862e442ee26388e189a7d7a`。新增 `responses_origins` 表和 `requests.failure` 可空字段，由 Ent 自动升级；无新增 data migration，两层上游不变。工作区未提交的分组用量修复不在本版。
  [发布任务 41640586579](https://github.com/Syh1906/axon-hub/actions/runs/41640586579) 全部成功，复用同提交 [Test 41639978133](https://github.com/Syh1906/axon-hub/actions/runs/41639978133)，Build、Lint 同样通过；双架构镜像和临时 PostgreSQL 启动检查通过。沿用既有精简流程 `publishBinaries=false`，没有再次修改工作流。UTC `13:07:13` [正式发布](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.15)并设为最新版本，唯一附件 [release.json](../output/implementation/release-syh15-20261103/release.json) 为 707 字节，SHA-256 `f03b7f4181d54c158801cf97b98ec8d1f5fe95cf62125c7ddf745cf824348577` 与 GitHub 一致。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:b4a2e22e65ef69c96e3db4add7a8f55d3ae9f048ecb5153777e9a0be12e5f58b`。云悠、泉哥依次部署完成；健康／版本／源码、首页资源、初始化与匿名鉴权、新表列及索引检查通过。数据库及其他容器未重建，未备份数据库，本轮配置副本已清理，旧正式镜像保留。泉哥 UTC `13:12:38` 观察到 1 条自然请求完成、2 条来源元数据写入；该短窗口不能证明全部续聊与上游错误已经消除。环境摘要差异、目录告警、恢复验收及未测边界见[发布部署记录](../.agent/summary/release-syh15-20261103.md)。

- 第十四版发布（2026-11-03）：版本 `v1.0.0-beta10-fork.7.syh.14`，包含 `1c09b0ca` 加密续聊与工具流终态、`d54e4012` 状态筛选完整计数及 `69cf3d64` 备用地址切换、容量拒绝、超时诊断与图片数字摘要。两层上游不变，无 schema/data migration；`publishBinaries=false`、`prerelease=false`。本地阶段自检与独立复审通过，同源码 Test、Build、Lint 及精简发布全部成功，云悠、泉哥依次更新并通过部署验收。分组用量日志的其他会话改动不纳入本版。
  正式源码 `83a228ae755b2e3c62a096569be98e8d781a23f2`；[发布任务 41599019736](https://github.com/Syh1906/axon-hub/actions/runs/41599019736) 复用 [Test 41598569915](https://github.com/Syh1906/axon-hub/actions/runs/41598569915)，双架构及临时 PostgreSQL 启动／版本／提交检查通过。UTC `07:56:48` 正式发布并设为最新版本，唯一附件 [release.json](../output/implementation/release-syh14-20261103/release.json) 的 SHA-256 为 `ab3297c9e328c2647fc4dbdd5607cce9f9cc2f3588b74ef0e58ffd6b49715dc6`，与 GitHub 一致。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:03810e634f6e7b1f9bc99dc8a63c5fff974eb5a156c722cb9eff8fcc867b065c`。两台本机／公网健康、版本与提交、首页资源、初始化及匿名鉴权通过；重建及健康等待分别为 `6.384`、`36.739` 秒，不等于逐请求中断实测。数据库、其他容器及原有配置不变，未备份数据库；本轮临时配置副本已清理，旧 `.syh.13` 镜像保留。泉哥观察到同一请求的上下文取消与 500 访问日志，复查健康且未新增同类错误；没有将其算作无错误运行或声称上游故障全部消除。验证边界及部署收据位置见[本轮发布记录](../.agent/summary/release-syh14-20261103.md)。


- 第十三版发布（2026-11-03）：版本 `v1.0.0-beta10-fork.7.syh.13`，包含 `7f592ffb` 的目录预算与列对齐、`c7c680bf` 的中断续聊、`a17b5cfa` 的目录上下文与渠道覆盖、`690011a5` 的今日模型指标及加载优化。两层上游不变，无 schema/data migration；`publishBinaries=false`、`prerelease=false`。本地验收与独立复审沿用各 topic 记录。
  新加坡时间 `09:43:20` 已[正式发布](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.13)并设为最新版本；源码 `38dc01bf864f10e2fb0d62037d7a656b728a5db7`。[发布任务 41560824804](https://github.com/Syh1906/axon-hub/actions/runs/41560824804) 复用同提交 Test 41560342807，双架构镜像、临时 PostgreSQL 启动／版本／提交检查全部通过；分支 Build 与 Lint 也通过。发布前仅同步既有目录测试夹具及其格式，未添加生产兜底。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:bf8607f51530c40f8b21ab0c6741a215443efe4155e7756b28dabdab14946a32`；唯一发布附件 [release.json](../output/implementation/release-syh13-20261103/release.json) 的 SHA-256 与 GitHub 一致。
  云悠、泉哥依次更新及部署验收通过，重建与健康等待分别为 `6.607`、`15.241` 秒，不等于逐请求中断实测；数据库、其他容器、资源及配置保持不变。未备份数据库，两台本轮临时配置副本已删除。全部容器无旧快照引用后删除两台本地快照镜像，可用空间净增加分别为 `194744320`、`194740224` 字节。
  [退役任务 41561989479](https://github.com/Syh1906/axon-hub/actions/runs/41561989479) 已删除旧快照的 3 个 GHCR 包版本及 3 个 Actions 附件，正式镜像与工作流历史保留。[退役收据](../output/implementation/release-syh13-20261103/retirement/retirement.json) 和[发布部署记录](../.agent/summary/release-syh13-20261103.md) 保留依据。真实供应商推理、计费及生产登录后全量交互未测。

- 目录与列对齐快照（2026-11-02）已从 `.syh.12` 基线构建并部署。源码 `7f592ffb2ee03e59f39ba98f8cd65a5ec47277eb`，快照 `snapshot-7f592ffb2ee0-41422746005-1`，[构建任务](https://github.com/Syh1906/axon-hub/actions/runs/41422746005) 全部成功。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:9691bd45d09c174c10034aff3261fe30aa5c3e18fb75a68becf5b48de0d2fc07`，部署依据 [snapshot.json](../output/implementation/snapshot-catalog-align-20261102/snapshot.json)。云悠、泉哥依次更新并通过部署检查，临时配置及被替换的 `.syh.12` 本地镜像已清理。
  分支提交使用 `[skip ci]`，云端测试集中在快照工作流执行一次。本地验收结论沿用前阶段。认证后目录与真实推理、计费范围见[部署记录](../.agent/summary/snapshot-catalog-align-20261102.md)。
  后续状态：2026-11-03 两台均已由正式 `.syh.13` 替代并验收；本地及 GHCR 快照镜像、该快照构建附件已按精确清单退役，旧清单与部署记录保留追溯，不能再依赖已删除的快照仓库产物回退。

- 第十二版发布（2026-11-02）：版本 `v1.0.0-beta10-fork.7.syh.12`，包含 `904478b5` 的自动目录及工具结果修复、`b8c6727c` 的渠道实时用量、模型统计与会话配色；无 schema/data migration，两层上游不变。`publishBinaries=false`、`prerelease=false`。
  发布流程改为核对并复用同一提交在维护分支上的最新成功 Test（push 事件），不再调用整套重复测试；缺失、未完成或失败时停止发布。双架构镜像与临时 PostgreSQL 启动检查保留。
  本地定向回归、浏览器验收及独立复审结果沿用[渠道与统计记录](../.agent/summary/channel-load-model-stats-20261102.md)和[自动目录记录](../.agent/summary/codex-auto-and-tool-name-20261102.md)，不因发版重复执行。
  新加坡时间 `16:31:43` 已[正式发布](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.12)，源码 `00098e7db017620e5fc1eb8af360efee4fef643b`；[发布任务 41412848581](https://github.com/Syh1906/axon-hub/actions/runs/41412848581) 全部成功，复用同提交 Test 41412294793；Build 与 Lint 同样通过。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:e521f04d75441fb5da3b94cab9a4249f483bf7ef7d98274660fd34d1aa52404c`，唯一附件 [release.json](../output/implementation/release-syh12-20261102/release.json) 的摘要与 GitHub 一致。
  云悠、泉哥依次更新及部署检查通过，数据库、资源配置与其他容器不变；不备份数据库，两台临时配置副本均已清理。泉哥观察到一条请求取消导致的 500，取消发起端未确定，未重放或主动发送收费推理。用户追加授权后已删除两台暂留的 `.syh.11` 本地镜像，各增加约 185.62 MiB 可用空间。完整证据与未测范围见[发布部署记录](../.agent/summary/release-syh12-20261102.md)。

- 第十一版发布（2026-11-02）：版本 `v1.0.0-beta10-fork.7.syh.11`，汇总 `.syh.10` 之后的
  Codex 多渠道目录定义、显示小数位设置、moego 局部优化及快照中的统计／列表修正。
  `publishBinaries=false`、`prerelease=false`，无新增 schema/data migration；沿用云端测试、
  双架构镜像和 PostgreSQL 启动检查。手动快照退役入口新增已公开正式发布替代支持，
  校验构建与清单身份，保留精确删除和共享摘要保护，5 项定向回归通过。
  新加坡时间 `12:06:36` 已[正式发布](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.11)，
  源码 `65ac7cdf7c3b58e83e95602654018299f864173d`，GitHub latest、非草稿及非预发布状态已核对。
  [发布工作流 41385737315](https://github.com/Syh1906/axon-hub/actions/runs/41385737315)
  全部成功，含完整后端、前端单元、发布脚本测试、双架构镜像及临时 PostgreSQL 启动检查；
  同提交的 Lint、Build、Test 亦全部成功。
  固定镜像 `ghcr.io/syh1906/axon-hub@sha256:59c2d12c74e3cd1fff14b5582fe2d6740f9c678cd0efd395864b2682c2285d7f`，
  唯一附件 [release.json](../output/implementation/release-syh11-20261102/release.json)
  为 707 字节，文件 SHA-256 为 `7358c50f87afd5c8d91bca2aa677daed57cd8e73dc9882bba34c3fb7c0644499`。
  两台目标服务器已依次完成应用升级与健康、版本、HTTPS 资源、鉴权边界及配置不变验收；
  不创建数据库备份，本轮临时配置副本全部删除。具体主机收据保留在私有维护资料。
  生产模型定义仍由管理员导入确认，没有自动确认未知渠道能力，未测试真实推理或计费。

- 按需快照（2026-11-02）：新增手动 `snapshot.yml`，指定维护分支完整提交与已正式发布基线，
  复用固定提交测试、双架构镜像及临时 PostgreSQL 启动检查；通过后保存 `snapshot.json`，
  不打 Git tag、不建 Release、不占 `.syh.N`，也不自动部署。程序版本使用基线加构建标识，
  镜像使用独立快照标签并按摘要部署。普通入口拒绝 schema／migration 变化；
  无本轮 schema 或 data migration。真实 Git 历史、清单与版本排序回归通过。
- 首个快照：`snapshot-0133f85cad6e-41334569588-1`，源码
  `0133f85cad6ee47da7e403ad6a9cb1644cc16f0a`，基线为正式 `.syh.10`；
  [Actions 41334569588](https://github.com/Syh1906/axon-hub/actions/runs/41334569588)
  的来源检查、后端／LLM 测试、前端单元测试、双架构构建及临时 PostgreSQL 启动检查全部通过。
  固定镜像为 `ghcr.io/syh1906/axon-hub@sha256:50233ad1eeea29c9d3708b02a0b28dfe5b642f8e70bd5f4f1fc0aaa2def3464f`，
  `snapshot.json` 曾保存为该任务附件；该快照现已被后续快照替代并退役，原工作流历史保留。
  正式 Release 仍为 `.syh.10`；具体生产部署记录留在私有维护资料。
- 已退役快照：`snapshot-30fbf51facbe-41337948306-1`，源码
  `30fbf51facbef1ec8ef2d97cccb172b4a0f2e8de`，包含统计页缓存重入与列表悬浮反馈修正；
  [Actions 41337948306](https://github.com/Syh1906/axon-hub/actions/runs/41337948306)
  的全部测试、双架构构建和启动检查通过，固定镜像为
  `ghcr.io/syh1906/axon-hub@sha256:1cd74d8f2fbee247e4513bfd5b704f6fc390f878960f529b2cf556a162e3618c`。
  没有新增 schema／data migration，也未创建正式 Git tag 或 Release。
- 上述第二次快照已被 `.syh.11` 替代，两台服务器确认无容器或回退引用后完成本地镜像删除。
  [预览 41386936106](https://github.com/Syh1906/axon-hub/actions/runs/41386936106)
  核对精确目标后，[退役 41387046399](https://github.com/Syh1906/axon-hub/actions/runs/41387046399)
  删除 3 个 GHCR 包版本及 3 个原构建附件，并复核不存在；
  [退役收据](../output/implementation/release-syh11-20261102/retirement/retirement.json)保留。
  原构建历史、正式 `.syh.10`／`.syh.11` 镜像和其他历史产物未删除。
- 旧快照退役：[预览 41338796608](https://github.com/Syh1906/axon-hub/actions/runs/41338796608)
  核对精确目标后，[执行 41338911491](https://github.com/Syh1906/axon-hub/actions/runs/41338911491)
  删除首个快照的 3 个 GHCR 包版本及 3 个构建附件，并检查目标已不存在；
  新快照、正式镜像、原工作流历史及非敏感退役收据保留。
- 快照由用户发起手动退役回收，不做自动检测、定时清理或发布钩子。
  清理时核对各目标实际部署及回退引用，只有已被验收正式版或新快照替代且无引用的产物才可回收；
  包括本地、GHCR 架构及多架构镜像和 Actions 附件，保留非敏感追溯收据。
- 手动退役入口 `retire-snapshot.yml` 使用仓库发布时已有的 `GITHUB_TOKEN`，
  默认只生成精确计划；执行时限定旧清单的镜像标签和原构建附件，拒绝共享标签／摘要，
  记录部分失败，不清除原工作流历史。它不检测或更新服务器，必须先由维护流程核对各台验收。

- 历史正式发布：**2026-11-02 00:00:48（UTC+8）** 发布 [v1.0.0-beta10-fork.7.syh.10](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.10)，源码 `9b726fbbcff8c3a96b000923c53c74e02a518054`；`draft=false`、`prerelease=false`，发布时 GitHub latest 已核对。两层上游基线不变，本条保留当时的发布记录。
- `.syh.10` 内容：费用／预算结算一致性、失败终态、正文短缓存与按需读取、有效样本成本统计、双向有界列表和模型候选加载。本台账这些 topic 中此前的“未发布”阶段描述现已随此版本发布。新增可空预留释放时间由 Ent 管理，历史账单与旧正文不自动改写；行为与升级边界见[本版发布说明](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.10)。
- `.syh.10` 验证：[Lint](https://github.com/Syh1906/axon-hub/actions/runs/41323209337)及[发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/41323212856)全部成功，含后端完整测试、前端单元测试、发布脚本、双架构镜像和临时 PostgreSQL 17 启动／版本检查。本地未重复测试或构建，分支重复 Test／Build 已取消；旧测试的直接正文读取和缺失夹具依赖按新存储契约修正，保留原结果断言。
- `.syh.10` 固定镜像：`ghcr.io/syh1906/axon-hub@sha256:a168c9c33110b9a9e01b22ea0ef38dab5cb26cf46dc9ca9ce38eb15ef8b1e0b6`，支持 amd64／arm64。`publishBinaries=false`，唯一附件为 707 字节的 [release.json](https://github.com/Syh1906/axon-hub/releases/download/v1.0.0-beta10-fork.7.syh.10/release.json)，其版本、源码、两层上游、平台、镜像摘要与运行地址已核对。
- 失败恢复：首次失败未公开产物；误建的 `.syh.11` 发布已取消并经用户授权删除 tag，修正后沿用未发布的 `.syh.10`，以精确旧值保护更新 tag。`.syh.9` 等已发布 tag／产物未修改；`.syh.10` 公开后同样保持不可变。

- 历史正式发布：GitHub 记录于 **2026-11-01 09:09:12 UTC** 发布 [v1.0.0-beta10-fork.7.syh.9](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.9)，源码 `7fe047bfac6161a65a5d63bdd116a82e5edec4b3`；`draft=false`、`prerelease=false`，发布时 latest 指向该版本。两层上游基线保持不变，未移动历史 tag。
- `.syh.9` 内容：请求／渠道列表与价格继承（`b4d7f3e5`）、存储维护与数据库传输（`6cdd8ee8`）、固定费／图片费用／CCH 测速及悬停修复（`d6d4fb8c`）。远端格式检查修正为 `3a5ede25`；`7fe047bf` 将过期的导入价格故障测试改为渠道写入后注入错误，保留事务回滚断言并确认不复制价格，未跳过测试或改变业务逻辑。新增归档表／字段及清理索引由 Ent 管理，生产历史账单不自动补算。升级与回退说明见[第九版发布说明](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.9)。
- `.syh.9` 验证：[Test](https://github.com/Syh1906/axon-hub/actions/runs/41290672323)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/41290672290)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/41290672300) 与[正式发布工作流](https://github.com/Syh1906/axon-hub/actions/runs/41291097605) 全部成功。发布 tag 重新运行全量测试，云端双架构构建、摘要合成及临时 PostgreSQL 17 启动／版本核验通过。
- `.syh.9` 固定镜像：`ghcr.io/syh1906/axon-hub@sha256:7baf4942ee92eb9c1cee7fa9e24e8c40cb2dfcdf66e07f403c4b042a5ef72c3f`。精简配置保持 `publishBinaries=false`，GoReleaser 及下载包步骤确实跳过，Release 仅含 706 字节的 [release.json](https://github.com/Syh1906/axon-hub/releases/download/v1.0.0-beta10-fork.7.syh.9/release.json)。已下载该小清单并核对 SHA-256、源码、两层上游、双架构与工作流地址；本地没有打包、上传二进制或拉取完整镜像。未执行生产部署。

- 上一正式发布：北京时间 **2026-10-31 19:25:49** 发布 [v1.0.0-beta10-fork.7.syh.8](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.8)，源码 `957ee29ad705bd3be53af8fd3698c8b8428ddf7b`；`draft=false`、`prerelease=false`，发布时已核实 GitHub latest 指向该版本。来源基线不变，未移动既有 tag。
- `.syh.8` 内容：基于 `.syh.7` 汇总正则价格与预算、模式／分项／长上下文计费、Codex目录与协议、Responses完整历史恢复、密钥快捷编辑、请求与统计交互。业务及发布准备提交 `eafba007`，云端检查修正提交 `957ee29a`。详见[第八版发布说明](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.8)和[累计差异](solutions/changes-since-syh7-20261031.md)。不新增数据库迁移，未执行生产部署。
- 发布流程优化：`release.config.json.publishBinaries=false` 默认只发布 GitHub 云端双架构 GHCR 镜像及固定摘要 `release.json`，跳过 GoReleaser 各平台包／校验和／schema附件；true 保留完整下载包流程。测试与PostgreSQL镜像启动检查保留，Docker上下文排除本地输出。实际附件从上版12个／377757202字节减少为1个／706字节（不包含GHCR镜像层和GitHub自动源码归档）。本版不供原生二进制下载升级。
- `.syh.8` 验证：[Test](https://github.com/Syh1906/axon-hub/actions/runs/41195789293)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/41195789327)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/41195789308) 及 [正式发版工作流](https://github.com/Syh1906/axon-hub/actions/runs/41196081617) 全部成功。发布工作流重新测试同一tag，构建amd64／arm64，连接临时PostgreSQL17进行固定摘要启动和版本检查；GoReleaser相关步骤确实跳过。首次Lint的导入／格式／注释及历史倒序遍历检查已修正，保留常规解析器处理非法请求体的原行为。
- `.syh.8` 固定镜像：`ghcr.io/syh1906/axon-hub@sha256:3db506ddbdbe6a9a270f67dabd65f1c38694c540104514de74b95cfc7ba3b992`。公开下载的 `release.json` 已核对版本、源码、两层上游、双架构和运行地址。GitHub Packages版本列表API因本机身份缺少read:packages权限未能另行查询；镜像证据来自成功的云端推送、合成及固定摘要拉取启动检查，不将其称为本地再次拉取验证。

- 上一正式发布：北京时间 2026-10-30 19:49:39 发布 [v1.0.0-beta10-fork.7.syh.7](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.7)，源码为 `d6dd042c544a9d32731e4aeb4ab56aee1e45a84f`；`draft=false`、`prerelease=false`，GitHub latest 已指向该版本。两层上游基线不变，使用新 tag，未覆盖历史版本。
- `.syh.7` 发布内容：包含 `.syh.6` 之后的默认服务商（`9e41e04d`）、图片规格计费（`6a519446`）、密钥分组（`6f8862b0`）、金额预算（`be9b673f`）、批量分发（`a69dc0e0`）、上游钱包与主线整合（`7ddfdbe3`／`9dc1c358`），以及请求筛选和逐次诊断（`30c46355`）。版本、更新日志和发布说明提交为 `5716ead6`；发布检查修正为 `d6dd042c`。具体升级与回退条件见 Release 说明，未执行生产部署。
- `.syh.7` 发布证据：维护分支 [Test](https://github.com/Syh1906/axon-hub/actions/runs/41046192670)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/41046192729)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/41046192847) 全部通过后推送 tag；[发布 Actions 41046479193](https://github.com/Syh1906/axon-hub/actions/runs/41046479193) 的来源核对、测试、双架构镜像、镜像合成、临时 PostgreSQL 17 启动／版本检查、二进制包与清单发布全部成功。共 12 个附件：9 个系统／架构安装包、`checksums.txt`、`config.schema.json`、[release.json](https://github.com/Syh1906/axon-hub/releases/download/v1.0.0-beta10-fork.7.syh.7/release.json)。9 个安装包的 GitHub 服务端摘要与校验和一致，部署清单下载内容的 SHA-256 与服务端记录一致；未重复逐平台运行安装包或本地业务验收。
- `.syh.7` 部署清单：已核对版本、源码、两层上游来源、工作流地址及 `linux/amd64`／`linux/arm64`；固定镜像为 `ghcr.io/syh1906/axon-hub@sha256:785ce33bbf14b98cc04fe6d8a8558932d10bd0b80943b41ba5443e863f147f35`。发布完成不代表生产机已升级，也不替代生产存量数据升级与恢复演练。
- `.syh.7` 首轮 CI 修正：`cmd/schema` 独立模块补齐图片解码所需的 `golang.org/x/image v0.45.0` 依赖与校验记录；旧 `PrepareForRetry` 测试改用真实内存执行记录和请求服务，并断言同渠道／下一模型重试决定落库。同包复测还补齐图片成本原始响应测试的真实执行记录与服务，并断言保存 HTTP 200；修正后 orchestrator 包测试通过。仅处理工作流实际失败，生产逻辑和发布检查未降级。
- `.syh.6` 历史正式发布：北京时间 2026-10-29 17:22:33 发布 [v1.0.0-beta10-fork.7.syh.6](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-beta10-fork.7.syh.6)，源码为 `92b62dee691fc1f864bbe9f26935d37b437d655c`；`draft=false`、`prerelease=false`，已核对 GitHub latest 指向该版本，远端 tag 指向同一源码。两层上游基线未变，既有 tag／产物未覆盖。
- `.syh.6` 发布内容：包含 `7ef215f1` 的 Key 优先级／模型批量关联、`83a82092` 的用量统计／消耗排行榜、`b78f041f` 的渠道全局／标签优先级。相关 topic 已同步版本归属；数据库升级与回退条件见该版本 Release 说明。生产部署单独执行，本次未升级生产机器。
- `.syh.6` 发布证据：维护分支 [Test](https://github.com/Syh1906/axon-hub/actions/runs/40844893742)、[Lint](https://github.com/Syh1906/axon-hub/actions/runs/40844893771)、[Build](https://github.com/Syh1906/axon-hub/actions/runs/40844893768) 均通过后创建 tag；[发布 Actions 40845466280](https://github.com/Syh1906/axon-hub/actions/runs/40845466280) 的测试、双架构镜像、临时 PostgreSQL 17 启动／版本检查、二进制包及部署清单步骤全部成功。附件共 12 个：9 个系统／架构安装包、`checksums.txt`、`config.schema.json`、[release.json](https://github.com/Syh1906/axon-hub/releases/download/v1.0.0-beta10-fork.7.syh.6/release.json)。已核对 9 个包的 GitHub 服务端摘要与校验和一致，另下载 3 个小附件并核对 SHA-256；未逐个平台运行安装包。
- `.syh.6` 部署清单：版本、源码提交、两层上游来源、`linux/amd64`／`linux/arm64` 与工作流地址均已核对，固定镜像为 `ghcr.io/syh1906/axon-hub@sha256:2dd9255e83225be643f1701d9d92c715d6cb35bb55792e7688d0108e36ebfa68`。临时数据库启动验证不代表生产存量升级或恢复演练已完成。
- `.syh.4` 历史发布证据：[Actions 40619850110](https://github.com/Syh1906/axon-hub/actions/runs/40619850110) 的测试、双架构镜像、临时 PostgreSQL 17 启动／版本检查、二进制包及部署清单步骤均通过。附件含 9 个系统／架构安装包、`checksums.txt`、`config.schema.json`、[release.json](https://github.com/Syh1906/axon-hub/releases/download/v1.0.0-beta10-fork.7.syh.4/release.json)。已核对清单版本、源码提交及镜像为 `ghcr.io/syh1906/axon-hub@sha256:90cc30d52ed2a71e760fb244b6bef1d5e9840ee9e2453cc9129a3ea6349cb263`；本次未执行生产部署。
- 当前行为：直接上游为 ChouUn/axon-hub，原始上游为 looplj/axonhub；
  `release.config.json` 分别固定两层 tag 和提交。自己的版本为 `<直接上游 tag>.syh.N`。
- 发布级别：`release.config.json.prerelease` 独立控制正式／预发布；正式版本设为 GitHub 最新，
  标题为完整版本号。上游名称中的 beta/rc 只用于追溯。更新查询按 GitHub 发布状态过滤；
  界面“包含预发布版本”纳入测试发布，修正随下一次程序构建生效。
- 发布：`.github/workflows/release.yml` 是唯一 tag 发布入口；复用现有测试，调用
  `docker-publish.yml` 向 `ghcr.io/syh1906/axon-hub` 发布 amd64/arm64 镜像，
  验证启动后由 GoReleaser 发布下载包、版本说明与 `release.json`。部署固定摘要。
- 来源与版本：`scripts/release/` 校验 tag、维护分支及基线；升级检查及 Windows 升级脚本指向本 fork，
  与迁移共享 `internal/pkg/xversion` 的数值感知比较，保护 `.syh.9 < .syh.10`
  及当前自己的版本早于下一次直接上游版本的顺序。安装和升级脚本改用本 fork。
- 独立生产机：沿用实际维护项目管理 PostgreSQL + Compose，私有
  `Syh1906/axon-hub-ops` 是可选部署实现，不是快照前提；先单台、再逐台，
  准备或验证失败停止后续机器，不自动回退数据库。
- 清理：删除旧每日 unstable 镜像工作流；模型目录定时同步仅原始上游启用；
  去掉上游 Homebrew 发布及构建后反写默认分支。保留 Go 模块路径和原始作者信息。
- 历史：ChouUn 的 `4dc42806` 将镜像发布到 `chouun/axon-hub`，
  `7fdbd2ae` 合入 beta10；本次独立发布替换其发布目标，不改写历史提交。
- 迁移：无新增 schema/data migration，已有迁移版本及行为不变。
- 验证：发布脚本覆盖独立编号、来源、分支与清单；版本比较补充双层 fork 顺序回归；
  ops 仓库覆盖摘要、首台凭据、备份与验证失败。执行结果以本次交付和 Actions 记录为准，
  未接入生产机前不声明真实数据库升级或恢复已验证。
- 详细规范：[独立发版与部署](zh/development/release.md)（[English](en/development/release.md)）。

## Bugfix Topics

### 系统和项目所有权变更（2026-12-27，rc1-fork.60）

- 本地提交 `7ee50dbdb` 回移[上游所有权校验](https://github.com/looplj/axonhub/commit/32e476e1c79a548997d7501976c162e94a81afc3)中与用户更新、加入项目和成员更新相关的部分。仅系统所有者能授予或撤销系统所有权。项目所有者只能管理自己项目的所有权，系统所有者可以管理所有项目。
- 保留本分支的目标用户权限检查、角色授权上限和插件限制。普通表单省略 `isOwner` 或回传持久化原值时不写这一列，避免覆盖并发变更。插件必须省略该字段。
- 项目成员权限与角色变更在同一事务中保存。只改成员身份或权限时不写系统用户表。角色写入被拒绝时，成员变更一并回滚。无需数据库迁移。
- 提交 `13de39450` 修正加入项目和更新成员后的关联查询。服务自行提交时解除记录与已结束事务的绑定。调用方传入事务或只传入事务客户端时，关联查询继续使用该事务，提交或回滚由调用方决定。
- 同步上游时运行 `go test ./internal/server/biz -run '^Test(OwnerChange|UpdateUserPermissionEscalation|ProjectOwnershipPermissions|ProjectMembershipReturnAfterSave|UserEditsPreserveConcurrentOwnership|UpdateProjectUser|AddUserToProject|PluginScopedUserAndRoleManagement)'`，核对拒绝后的持久化状态、普通编辑和成员保存后的关联查询。

### 执行记录读取范围（2026-12-27，rc1-fork.60）

- 本地提交 `7e0f9cc7d` 参考[上游执行记录授权修复](https://github.com/looplj/axonhub/commit/6d0373d7e4d5434fbf4e424d66b13e3978e74d7d)，让执行详情和关联执行列表复用所属请求的读取策略。额外核对请求存在且项目一致，执行记录的写入规则保持原样。无需数据库迁移。
- 保留管理端按项目查看其他成员请求的语义。[项目服务账号](zh/guides/permissions.md#服务账号密钥的作用域)持有 `read_requests` 即可只读查询本项目请求和执行，个人密钥不能凭该作用域取得同等权限。推理调用原有的 `write_requests` 规则不变。
- 同步上游时运行 `go test ./internal/scopes ./internal/server/gql ./internal/server -run '^Test(RequestExecutionProjectAccess|RequestExecutionNodeAccess|UserProjectScopeReadRequestsRulePreservesProjectAudit|AdminGraphqlServiceAccount|CodeGatewayReadOnlyIntegration)'`，核对跨项目隔离、正文与流式片段的可见性，以及只读账号的写入限制。

### 引导状态读取误触发修复（2026-11-10）

- 本地修复，未发布／部署：首次系统引导和模型设置引导只在状态查询成功时决定是否启动；离线暂停、首次读取失败不再被当成首次使用。后台刷新失败保留已有记录和已显示引导的操作流程。
- `frontend/src/features/system/data/system.ts` 移除读取失败时伪造的完成记录，错误交给既有查询处理和重试机制；`onboarding-provider.tsx` 与模型页面按查询成功状态判断。服务端成功返回空记录时仍显示首次引导，未完成子引导、完成／跳过和权限边界保持原有规则，无数据库迁移。
- 定向验证：在 `frontend/` 执行 `node --test src/features/onboarding/onboarding.test.mjs src/gql/graphql.test.mjs`，6 项引导回归和 10 项请求回归通过。独立 `gpt-6.1-sol / max` 审查未发现代码阻断项，补充验证三类引导的“完成成功 → 刷新失败 → 读取恢复”均保持关闭；主执行者自检并将本记录归入 Bugfix Topics。
- 浏览器补验：内置浏览器在 `http://127.0.0.1:5191/` 挂载真实 React 引导组件，使用合成响应覆盖无缓存离线暂停、首次读取失败、恢复完成、成功空记录、跳过后刷新失败；显示与关闭结果符合预期，最终控制台无新增错误。该结果是局部组件验收，未覆盖完整页面长时间闲置、真实后端或生产现场，不能据此确定用户当时的网络故障原因。未运行 lint／构建，未改后端、数据库或界面设计。
- 同步上游时核对共享查询及两个显示入口，保留“未取得状态不启动引导”的边界，不能只关闭窗口聚焦刷新来隐藏问题。

### 渠道控件刷新与执行统计（2026-11-09，待发布）

- 原因：健康条查询没有轮询；渠道成功率只看请求最终渠道，漏记切换前失败；首字／速度跨桶平均使用总请求数而非有效样本数。速度展示与 CCH 公式不同，持久化计时还混入路由评分的 10 毫秒下限。
- 实现：渠道状态／负载 5 秒、上游／今日用量 30 秒、健康条 60 秒独立更新，100 个 ID 分批，按单元格订阅。请求页渠道读取消除逐行查询；SQLite 会话历史批量窗口计算，PostgreSQL 保留实测更快的有界索引路径。上游状态两次批量读取，门控配置一批读取；分组选项改轻量查询，统计缓存 v5 合并并发计算。
- 统计契约与历史限制见[双语统计文档](zh/development/consumption-statistics.md#模型明细)。`usage_archives.kind=execution` 保留各执行事实，`channel_probes` 增加两个样本计数，速度版本 3；Ent 自动升级，不改已发布迁移。费用归属和预算结算不变。
- 核对重点：渠道一败一成分别归属；同渠道多次执行通过已有账目关联匹配用量；空状态帧不算首字；重试重新计时；旧数据无依据不补造。验收证据见[本轮记录](../.agent/summary/channel-refresh-statistics-20261109.md)。本地实现与验收不代表生产已部署。
- 独立复审闭合：动态错误菜单补充字段订阅；请求仍保留时保护执行归档；真实 0ms 与未知计时区分；仪表板日查询保留仅首字样本，无健康采样时渠道仍按全部尝试聚合，跨日图例使用首字和速度各自样本数。GraphQL 与生成模型同步，定向测试及真实本地接口／浏览器补验通过；未扩大为生产部署或全库重构。


### 长会话追踪解析与正文留存标记

- beta12-fork.2（已发布）：真实追踪含 1193 个串联节点，接口返回正常但前端递归 Zod 校验发生 `Maximum call stack size exceeded`；相同数量的宽树不触发。改为显式栈逐节点校验，保留顺序、所有节点、日期、默认数组、null 及深层错误路径，不以吞错或截断处理。源码为 `frontend/src/features/traces/data/schema.ts`；测试覆盖 1193／5000 层、分支、非空 span 和非法字段。多个节点同时非法时报告首个非法节点的全部错误，数据仍整体拒绝。
- `internal/server/biz/trace.go` 在两侧协议解析前识别既有 `_axon_payload` 留存标记。关闭保存／缓存到期是已知无正文状态，不再将其作为供应商 JSON 解析并刷告警；另一侧有效正文继续产生 span 与用量元数据。可用缓存仍先由原加载入口解引用，真实非法正文保持原错误处理。Chat／Responses 两协议、六种不可用状态、请求／响应／双方三种组合共 36 个子用例通过，现有追踪树及预览测试通过。
- 本地真实接口使用 1193 请求的隔离合成追踪，确认返回深度 1193；平铺、流程、树形和线程抽屉可查看，重启后无留存标记引起的转换告警。视图仍有大量 DOM，未宣称长树渲染性能已优化；节点校验合成宽树约增加 0.064ms，不代表生产页面性能。
- 无 schema/data migration、缓存格式或模型转发变更。同步上游时同时核对递归 schema、两处追踪消费者、正文加载后不可用标记的处理。修复与验证已由独立 `gpt-6.1-sol / max` 复核；完整记录见本地 `.agent/summary/beta12-production-validation-20261107.md`。

### 智能体消息加密标记丢失与无效重试

- 状态：2026-11-07 本地阶段验收通过；独立 `gpt-6.1-sol / max` 审查及主执行者自检发现的四类遗漏已修复，最终复核无剩余阻塞；已随 `.syh.19` 发布并部署双机，未追加生产收费续聊验收。
- 问题：Responses 转换器未表示 `encrypted_function_args`，普通响应、流式响应和历史回传均会丢弃明确的明文标记 `[]`。Codex 多智能体直接调用在标记缺失时可能将普通文字送入加密消息路径；泉哥现场已观察到此类误标，但历史上游分片已过期，不能把全部现场误标归因于网关。来源协议见 [Codex 官方提交](https://github.com/openai/codex/commit/03edf16f0bce2c454fc9a8ddb382e9c23c114f7f)。这不是直接 cherry-pick，采用本仓库转换器适配。
- 行为：缺失、空列表及非空列表分别保留；覆盖 item.added、item.done（含省略 status）、最终响应聚合、非流式响应和历史调用。仅在同一请求较早的 collaboration 调用明确标记明文、message 值完全匹配且接收路径可对应时修复后续 agent_message 内容块；保留原生消息身份、顺序及未知内容。转换、透传和 compact 输入采用同一修复条件；原始项插回位置按结构化转换结果计算，避免 system 移出及无签名 reasoning 省略时丢消息。
- 错误处理：`invalid_encrypted_content` 无论是否绑定来源都不在同一渠道重试，已允许的备用渠道仍可参与；不计为渠道健康或熔断故障，含流已经交付后的收尾。无状态错误及 response.failed 中该错误码在输出开始前按 HTTP 400 返回，开始后通过失败事件保留错误原因；原 HTTP 状态与错误详情不伪造，请求失败记录仍保留。缺少明文证据的旧历史不会自动改写。
- 代码：`llm/transformer/openai/responses/{encrypted_arguments,agent_message_history,model,inbound,inbound_stream,outbound_convert,outbound_stream,aggregator,compact_inbound,request_extensions}.go`；`internal/server/orchestrator/{outbound,pass_through,responses_continuation_route,health_gate_outcome,health_gate_middleware,model_circuit_breaker,stream_terminal}.go`。
- 验证与同步：新增合成协议夹具、普通／流式／历史回传、明文证据边界、compact／透传、单渠道一次调用与备用渠道回归；Responses 包测试及 orchestrator 定向测试通过，无 schema/data migration。同步上游时保留空列表语义与分片结束阶段标记，不能按密文前缀猜测明文或补空标记。详细命令及边界见[修复记录](../.agent/summary/agent-message-encryption-20261107.md)。

### 渠道协议策略与协议路由总览（2026-11-17，已随 rc1-fork.7 发布并更新双机）

- 2026-11-20 本地修复 Alpha Search 的选路报错。项目、密钥和请求条件内有匹配模型、但缺少搜索端点时，返回 HTTP 422 和 `no_compatible_endpoint`，失败记录保存同一原因。同步上游时核对模型不可见、仅有 Responses 以及已配置搜索端点三种情况，确保前两种没有上游执行。见[搜索接口](zh/api-reference/openai-api.md#codex-alpha-search-api)。
- 渠道 `settings.protocolPolicy` 分离客户端协议白名单与“仅同协议”。缺省保留自动转换；Responses HTTP／WS 允许传输适配，专用图片／音频接口不受聊天策略影响。候选筛选、模型重试、健康门控重新选型及最终发送共用策略判断，不新增路由引擎或数据库迁移。
- 管理页“协议路由”展示公开且启用的聊天模型、实际型号、同协议／转换／条件／排除渠道。要求系统级 `read_channels`，历史另需系统级 `read_requests`；不继承当前项目，不读取请求正文。统计按渠道去重，列表每页 20 条，明细按需加载，无后台轮询或供应商调用。历史证据与实时健康分开，详见[使用说明](zh/guides/channel-management.md#协议路由总览)。
- 转换边界：Chat `n != 1` 明确拒绝，`stop`／`logprobs` 参与能力筛选；DeepSeek `json_schema` 不再降级为 JSON object，自定义 Chat 路径保留提供商思考适配；聊天请求排除非聊天出口。端点探测只有成功且符合协议的响应才报告支持。
- 阶段独立复核修正：公开模型先按全类型解析优先级再筛聊天类型；成功证据用不可变发起时间，防止正文清理刷新 `UpdatedAt` 形成假验证；别名先筛条件／协议再按原顺序去重，未知条件影响协议时保留分支。Chat↔Responses 概率请求明确拒绝（含 include-only），原生 Responses HTTP／WS 继续保留原始概率正文和流事件，不增加概率转换实现或迁移。定向复现及验证见[阶段复审记录](../.agent/summary/protocol-routing-implementation-20261116/review.md)。
- 同步上游时核对策略保存／回读、默认值、所有候选入口及最终发送、Responses 传输身份、条件三值判断、模型公开 ID 和精确／规则优先级，以及历史查询权限。生成的 GraphQL 与前端路由需同步。定向测试及隔离真实接口／浏览器验收记录见[实施记录（本地）](../.agent/summary/protocol-routing-implementation-20261116/implementation.md)；未验证真实供应商；现已随 rc1-fork.7 发布并完成双机基础验收。

### 协议原生字段与跨协议能力边界

- 状态：2026-11-11 随 `v1.0.0-rc1-fork.3` 正式发布并完成双机基础部署验收。承接同日官方 API／LiteLLM、Bifrost、New API 调研，范围为已复现的字段、签名、终态和工具能力丢失，不新增协议入口；真实供应商完整兼容性未据此宣称通过。
- Anthropic：保留 `output_config.format`、思考绑定控制、容器和原始停止状态，贯通普通响应、流式与聚合；JSON Schema 约束映射到已有支持协议，不能等价转换的控制显式拒绝，不自动继续调用模型。
- Gemini：按原位置保留思考、媒体和工具签名；使用引用元数据，避免额外复制图片。补齐响应文件引用，保留独立签名及结束分片。流式聚合不再按内容类别重排，仅合并跨分片连续的无签名文本；工具空参数对象保持。
- 共享能力判断用于候选协议选择与实际发送边界，限制无法表示的 Responses 原生工具／状态、Google 内置工具等；删除自定义工具历史后继续转发的旧分支。普通函数 namespace 和文本不受影响，默认透传、权限、重试预算与媒体专用入口保持。
- 验证、兼容边界与命令见[实现记录](../.agent/summary/protocol-fidelity-20261111.md)。同步上游时同时检查原生字段、聚合顺序和候选／最终协议约束，不能只保留某一处校验。
- 同日独立复审补齐停止文本被后续用量覆盖、Responses 原生请求的 HTTP／WS 优先级、自定义工具结果类型、Anthropic 未建模原生工具及服务端历史、原生工具候选过滤、Gemini 无签名混合块顺序，以及 Claude Code beta／原生工具选择名称。继续复用已有结构、定向回归和无候选处理，详见[独立复审记录](../.agent/summary/protocol-fidelity-review-20261111.md)。

### DeepSeek 原生 Responses 思考记录保留

- 状态：2026-11-11 随 `v1.0.0-rc1-fork.3` 正式发布并更新双机，未收费重放原请求。泉哥 `#85507` 的 Codex 请求含 4 个思考项，转发到 DeepSeek `/responses` 后全部消失，导致 400 要求回传 `reasoning_text`；请求透传未启用，与模型目录无关。
- 根因：统一消息只表示摘要，遗漏 `content[].text`；重新组装时还要求签名符合 OpenAI 外观，把 DeepSeek 原生项过滤掉。普通响应解析存在相同正文丢失。
- 实现：`llm.ReasoningItem` 增加可选的原生 Responses 信息，区分正文与摘要并保留分段、状态及不透明内容；请求、普通响应及序列化共用转换。跨协议使用完整正文，保留原有外来签名过滤。不新增数据库迁移、默认开关或供应商重试。
- 验证：合成原始症状、关闭／开启透传的真实管线、原生流式事件、普通响应、序列化、Chat 转换及既有相关回归。同步上游时检查是否已完整表示原生思考项，不能仅删除密文过滤而遗漏正文。命令、结果和限制见[修复记录](../.agent/summary/deepseek-responses-85507-20261111.md)。

### Responses 失败终态的记录与结算

- 2026-11-03 两轮复审修正了交错工具提前完成、异常终态重复及无用量时丢失结果的问题。参数增量逐段传递；上游明确完成的工具及时交付，缺少单项完成信号时才等待本轮成功结束，后续失败保留前面工具的完成状态。新增完成事件不重复发送函数名称和调用 ID。Responses 整包、管线及两层网关定向测试通过，独立收敛复核无待处理项。上游主动停滞仍待供应方证据，详见[阶段复审及边界](../.agent/summary/responses-stage-review-20261103.md)。

- 流式故障处理增量已随 `.syh.14` 发布。预读阶段识别结构化失败并交给既有重试流程，已交付输出后通过失败事件结束。失败或未完成的工具生成保留未完成状态，避免生成 `arguments.done` 或将工具项标记完成。Responses 转换与原始终态观察保留错误的 `code/type/message/param`，两层网关转发保持错误正文，包括上游的 `basispoints_tool_arguments_stalled`。定向回归及 `llm` 的 pipeline、Responses 转换器测试通过，覆盖函数工具、自定义 `exec` 工具经过两层网关后的未完成状态、唯一失败事件、完整错误字段，以及预读失败与成功终态。现场原始分片确认该错误来自上游失败事件，自定义工具定义在请求转换前后一致。上游检测器触发前的内部输出仍待供应方核查。

- 状态：本地修复及独立审查完成，未发布。流式失败、未完成或取消不会被后续 DONE 改成成功；非流式同样依据响应状态，HTTP 200 不代表业务成功。请求、执行、性能记录保留失败，失败且无用量不推算固定费，有可信用量仍结算。
- 实现：`llm/transformer/openai/responses/terminal.go`、入站／出站转换及 `internal/server/orchestrator/stream_terminal.go` 和直接调用方。无新增 schema 或 migration。非流式真实管线和终态往返回归通过；用例、命令和未验证项见[本阶段汇总](../.agent/summary/request-stage-review-20261101.md)。

### 角色删除后允许复用名称

- 归属：修正上游角色软删除与名称唯一约束不一致的问题；已对照直接上游
  `v1.0.0-beta10-fork.7`（`b205ae8e`），原约束同样未包含删除标记。
- 行为：系统角色、同一项目内的角色在单个或批量删除后可重新使用原名称，编辑角色也可
  使用已删除的名称；仍保留删除记录，且有效角色之间不能重名。
- 代码：`internal/ent/schema/role.go`，以及重新生成的 `internal/ent/migrate/schema.go`、
  `internal/ent/internal/schema.go`。
- 迁移：沿用软删除实体的 `deleted_at` 唯一性约定及原索引名，由 Ent 自动替换旧索引；
  无新增 data migration，不修改已发布迁移。启动时关闭自动迁移的部署需要先同步 schema。
  索引为两个整数列与原有名称列，未增加字符串索引宽度，名称低于 63 字节。
- 验证：`role_test.go` 覆盖系统／项目、单个／批量删除、重建、重命名和有效名称冲突；
  新增 `role_upgrade_test.go` 先复现旧索引的名称冲突，再覆盖 SQLite 旧索引升级、
  索引缺失后重试、重复迁移及历史记录保留。MySQL／PostgreSQL 实例升级未验证；
  无新增持久 fixture。
- 同步上游注意：核对上游角色索引是否已包含删除标记；保留名称复用与升级路径测试。

### 系统用户管理的授权上限与所有者保护

- 归属：修正 `UpdateUserStatus` 缺少目标权限检查，以及创建账户、追加权限、设置系统
  所有者标记时未完整检查授权上限的问题。
- 行为：非所有者用户管理员不能停用系统所有者或拥有其未持有权限的用户；拒绝操作时，
  目标账户状态和个人 API Key 均不改变。合法停用仍禁用个人密钥并在提交后清理用户缓存。
- 行为：创建账户时直接权限和角色均不能超出操作者的授权范围；编辑账户的 `appendScopes`
  遵循与 `scopes` 相同的上限。非系统所有者不能将自己或其他账户设为系统所有者；普通
  账户表单携带 `isOwner: false` 仍能正常保存。
- 代码：`internal/server/biz/user.go`、`internal/server/biz/user_test.go`，新增
  `internal/server/biz/user_permissions_test.go`。
- 验证：使用正常用户上下文验证停用拒绝及无副作用；新增测试复现修复前 5 条创建／编辑
  提权路径成功，修复后验证全部拒绝且无账户残留或权限变化，同时覆盖合法授权与编辑。
  复用合法停用、重新激活不恢复个人密钥和缓存失效用例。无 schema、data migration、
  缓存结构或持久 fixture 变化。
- 边界：此修复保护系统账户管理的上述入口；项目成员／全站账户、项目渠道／全站渠道的
  完整隔离尚未实施，不能据此将当前系统视为已具备独立托管的权限边界。
- 同步上游注意：创建、编辑和状态变更不得绕过相应授权检查；校验必须先于账户或密钥写入。
- 角色名称与用户权限的定向验证命令（仓库根目录，2026-10-28 通过）：

  ```shell
  go test ./internal/server/biz -run 'Test(CreateUserGrantPermissions|UpdateUserPermissionEscalation|UpdateUser_|UpdateUserStatus|CreateRole|RoleNameReuseAfterDelete|RoleNameIndexUpgrade|UpdateRole|DeleteRole|BulkDeleteRoles|CanGrant|CanEdit|TraceStickyKeyProvider|RendezvousSelect|RequestCostSnapshotUsesSelectedKeyAndSurvivesLaterChanges|AppliedUpstreamRateExpiryAndZero)' -count=1
  ```

### 自动补全候选列表按交互展开

- 归属：修正上游已有 `AutoComplete`、`AutoCompleteSelect` 的焦点与候选列表交互。
- 行为：获得焦点本身不展开候选列表；点击、输入或上下方向键可以打开，Escape、Tab 或
  切换到其他字段会关闭。切换两个自动补全字段时，不再把另一个输入框误认为当前列表内部。
  屏幕阅读器读取的展开状态与可见列表一致。
- 代码：`frontend/src/components/auto-complete.tsx`、`frontend/src/components/auto-complete-select.tsx`。
- 验证：本地浏览器检查初次打开、输入筛选、方向键打开、Tab 关闭及候选列表与输入框的对齐。
- 迁移与 fixture：无 schema、data migration 或持久 fixture 变化。
- 同步上游注意：保留输入、点击与键盘操作入口，以及仅保护当前输入框的外部交互判断。

### 渠道 tab 按供应商聚合

- 归属：修正上游已有渠道 tab 的分组与筛选；上游 `fa74d927`（PR #150）已提供 tab，
  `ea31f440`（PR #1734）调整过前缀分组。此处替换错误的分组依据，不是新增渠道 tab 功能。
- 行为：渠道列表顶部 tab 按 `CHANNEL_TYPE_TO_PROVIDER` 把同一供应商的协议变体聚成
  一组：`deepseek` / `deepseek_anthropic` 归入 DeepSeek，`moonshot` /
  `moonshot_anthropic` / `moonshot_coding` 归入 Moonshot。标签与图标取自
  `PROVIDER_CONFIGS`，tab 筛选使用该组实际类型列表而不是类型名前缀；未在映射中的
  类型保留独立分组，不会消失。顺带补齐映射缺失的 `ollama_anthropic`。徽章列原本已
  显示供应商，未改。
- 动机：上游按下划线前缀折叠，且只在裸前缀类型同时存在时才折，导致
  `moonshot_anthropic` + `moonshot_coding`、`opencode_go` + `opencode_go_anthropic`
  各自成组，而 `github_copilot` 又被误并入 GitHub。
- 同步上游注意：上游 `aa8e7c81`（beta8 起）也把 `ollama_anthropic` 映射到 ollama，
  合并后为同一行，不再是 fork 差异。
- 提交：`54fab437`（`feat(channels): 按供应商聚合渠道 tab`）。
- 代码：`frontend/src/features/channels/utils/group-channel-types.ts`、
  `frontend/src/features/channels/components/channels-type-tabs.tsx`、
  `frontend/src/features/channels/index.tsx`、
  `frontend/src/features/channels/data/config_channels.ts`。
- 迁移：无。
- 测试与 fixture：`frontend/src/features/channels/group-channel-types.test.mjs`、
  `scripts/e2e/fixtures/channel-groups.sql`。

### 透传预读队列循环等待

- 问题：启用流式透传与重试时，首个有效内容前的空 thinking 或被转换器跳过的事件可填满
  64 槽原始队列；消费者等待预读结束，生产者等待消费者，导致请求卡到取消或总超时。
- 来源：上游 [#2150](https://github.com/looplj/axonhub/issues/2150)、
  [#2580](https://github.com/looplj/axonhub/pull/2580)。参考 #2580 的分阶段暂存方案，
  fork 增加原始事件预算，不直接采用无界 backlog；保留重试前事件隔离及接入后的背压。
- 提交：`cbea376e`。
- 行为：每次尝试在消费者接入前暂存最多 4096 个原始事件、64 MiB 的 data/type/id 字节，
  超限返回不可重试的 `ErrPreCommitBufferExceeded`，不暴露失败尝试的内容；接入时有序交付，
  重试重置释放旧暂存。合法的单个 32 MiB SSE 事件仍可通过原始字节预算。
- 边界：未改变首个有效内容前不向客户端输出的语义；长思考仍可能触发客户端或代理的等待上限。
- 代码：`internal/server/orchestrator/pass_through.go`、`state.go`、`outbound.go`。
- 验证：真实 HTTP Anthropic 上游立即发送 200 个空 thinking delta，透传和重试开启时完整
  接收 206 个事件及 `message_stop`；行为回归覆盖跳过事件、事件顺序及事件数/字节上限。
- 迁移：无 schema、data migration 或持久缓存结构变化；无新增 fixture。
- 同步上游：核对 #2580 合并后的实现，不能丢失原始事件资源预算和取消时错误读取的同步保障。

### 渠道测试受后台请求超时限制

- 归属：上游已有渠道测试入口的通用超时与事务问题，慢聊天请求同样可触发；并非只属于
  fork 生图渠道拆分功能。
- 问题：渠道测试经 `/admin/graphql` 触发，该路由挂 `server.request_timeout`
  （默认 30s），正式 `/v1` 接口则用 `server.llm_request_timeout`（默认 600s）。
  生图上游约 40 秒返回时，测试在 30 秒被掐断并报 `context deadline exceeded`，
  上游却已成功并计费。聊天测试几秒即回，此前未暴露。
- 行为：新增配置 `server.channel_test_timeout`（默认 `180s`）。单个测试、单 key 测试与
  批量 key 测试入口用 `xcontext.DetachWithTimeout` 脱离请求 deadline，改以该值为上限；
  `http.Server` 的 `WriteTimeout` 取 `request_timeout`、`llm_request_timeout` 与该值的
  最大值。设为 `0` 保持原行为。测试脱离请求取消后，控制台断开也会跑到结束或超时。
  GraphQL 事务中间件对这三个 mutation 改为按字段跳过事务（上游只按操作名跳过前两个，
  匿名操作与单 key 测试仍被包进绑定请求 context 的事务，超时即回滚）。
- 边界：正式接口不受影响；反向代理（nginx、Cloudflare）的读超时需自行放宽。系统设置
  「重试策略 → 非流式传输超时」若开启，仍会在更早时刻以 pipeline 自己的错误终止。
- 提交：`321cfba5`（`fix(channels): 渠道测试改用独立的 channel_test_timeout`）；
  `ea465c71`（`fix(channels): 渠道测试 mutation 按字段跳过请求事务`）。
- 代码：`conf/conf.go`、`internal/server/config.go`、`internal/server/server.go`、
  `internal/server/orchestrator/tester.go`、`internal/server/gql/resolver.go`、
  `internal/server/gql/graphql.go`。
- 迁移与测试：无迁移；`internal/server/orchestrator/tester_timeout_test.go`
  （`TestTestChannelOutlivesRequestDeadline`，本地慢响应 mock 复现，修复前报同样错误）；
  `internal/server/gql/graphql_skip_tx_test.go`。本机 Docker（`axonhub:local`，SQLite）
  对照验证：mock 生图上游 45 秒返回，默认配置下 `testChannel` 与 `testChannelAPIKey`
  均 45 秒成功；`channel_test_timeout=0` 时两者 30 秒失败并报同样错误。
- 同步上游注意：`NewSchema`、`Dependencies` 与 `NewTestChannelOrchestrator` 多了一个
  参数，上游改动这些签名时需重接；若上游为 GraphQL 路由或渠道测试引入自己的超时，
  以上游为准并移除本配置。

### 错误响应读取配置缺少内部权限

- 状态：2026-11-03 本地修复及定向回归通过，未发布、未部署。
- 问题：API Key 请求在普通错误转换或流式错误收尾时重新读取 `retry_policy` 中的上游错误展示策略；主处理流程的内部权限没有传回外层，缓存未命中时被系统设置权限规则拒绝。请求已取消或超时也会使收尾读取失败，导致告警并回到默认透传，隐藏／自定义文案可能不生效。
- 行为：两条错误出口共用限定为 10 秒的内部设置读取，保留原请求身份信息及数据库连接，只对该次读取授予内部权限并脱离原取消状态；不放宽调用方读取系统设置的权限，不调整重试次数、选路或上游错误码。
- 代码与验收：`internal/server/api/upstream_error_policy.go`、`chat_test.go`。旧测试仅在配置准备阶段保留测试权限，实际调用使用普通 API Key 身份；新增取消／期限到达后的普通与流式错误、调用方权限不扩散回归。修复前复现相同权限告警和错误文案失效，修复后定向 API 回归通过。无 schema/data migration，未执行 lint/build。详见[实现记录](../.agent/summary/retry-policy-permission-20261103.md)。
- 同步上游重点：保留普通错误与流式收尾两条入口；若上游改为直接传递已读取的错误策略，可由该流程替代本地设置读取，不重复扩大整个请求的权限。

### 上游超时重复等待与请求取消误报

- 状态：2026-11-03 本地修复及定向回归通过，未发布、未部署。
- 问题：泉哥多次续聊在同一来源收到 524 后又重复等待两轮；请求随后被取消时，数据库记为取消，但 HTTP 出口仍返回 500 并记录内部错误。纯 HTML 超时页进入错误正文，缺少直接可读的超时提示。
- 行为：明确的 504／524 先使用已开启的地址故障转移，再交给现有候选渠道流程；同一来源不再重复重试或轮换模型。完整历史续聊允许备用地址／渠道，仍依赖上游响应 ID 时保持来源约束；无允许的替代时结束，503 仍沿用原重试策略。HTML／空超时消息转换为明确提示，原状态码、供应方错误码及错误链保留。仅在请求上下文和返回错误都表示取消时使用 499 及取消日志，避免覆盖同时发生的真实上游错误或期限超时。
- 代码与验收：`orchestrator/outbound.go`、`request_failure.go`、`api/chat.go`、`upstream_error_policy.go` 及对应测试。已覆盖普通渠道切换、备用地址、加密续聊 503／504／524、HTML 消息、取消与真实错误竞争；既有错误展示配置和权限回归仍通过。原上游为何超时、外部连接为何取消并未由本次消除。无数据库迁移；详见[实现与验证记录](../.agent/summary/catalog-error-flow-20261103.md)。
- 同步上游重点：保留地址和渠道重试的先后关系、重试预算及流已开始后的边界；保留尚未展开的上游响应 ID 来源约束，完整历史可切换有效来源。

### Responses 错误缺失状态码误发 200

- 状态：2026-11-03 本地修复及定向回归通过，未发布、未部署。
- 问题：上游 `error` 事件允许不带 `status`，内部错误因此保留 0。Responses HTTP 出口原样传递该值，Gin 忽略 0 后以默认 200 返回错误正文。泉哥 `#20915` 的日志与该路径一致，但原始上游事件未留存，具体字段属于有证据支持的推断。
- 行为：在 `responses.InboundTransformer.TransformError` 将缺省 0 默认映射为客户端 502；2026-11-07 对明确的 `invalid_encrypted_content` 改为 400，详见上方智能体消息条目。保留显式错误状态、错误码和说明，不修改原错误对象或伪造执行记录的上游 HTTP 状态。
- 代码与验收：`llm/transformer/openai/responses/inbound.go`、`internal/server/api/chat_test.go`。真实转换器与 Gin 的本地回归在修复前复现 200，修复后返回 502 且内部状态仍为 0；原 429、取消及期限分类回归通过。无数据库迁移，供应方断流及限流原因未由此消除。详见[本轮审查与验证记录](../.agent/summary/catalog-error-flow-20261103.md#独立审查与追加诊断)。
- 同步上游重点：错误事件解析与 HTTP 出口职责分开；不要为修正客户端状态而把合成 502 当作真实上游 HTTP 状态参与重试或故障转移。

### 上游限流冷却未阻止发送

- 状态：2026-11-04 本地修复、定向回归及独立审查通过，未发布、未部署。
- 问题：上游 429 的 `Retry-After` 只影响渠道排序，唯一候选或绑定续聊仍可能在冷却期间继续发送；协议错误转换也会丢失恢复时间。
- 行为：发送前检查已有渠道冷却，沿用原解析上限及无头不自动冷却的规则；本地拒绝不消耗 RPM、不延长冷却、不计为供应方健康／熔断／性能失败、不触发凭据规则，未发送预算预留释放。普通请求及完整历史续聊沿用允许的备用候选，仍依赖上游 ID 时不换来源；无可用候选返回本地 429 和剩余 `Retry-After`，执行记录标记网关拒绝，不伪造上游状态。
- 错误出口：上游 429 的恢复时间随原因链保留，仅 `Retry-After` 可外传；Chat Completions、旧 Completions 与 AI SDK DataStream 优先序列化已转换的错误，避免原因链中的原始异协议／非 JSON 正文绕过转换。隐藏／自定义文案继续生效。
- 代码与验收：`orchestrator/rate_limit_admission*.go`、`rate_limit_tracking.go`、`outbound.go`、健康／熔断／性能／执行记录处理、`api/upstream_error_policy.go` 及相应转换器。新增 `upstream_cooldown_test.go` 验证预算、凭据、RPM、候选和来源绑定；API 的四入口、三策略及三种错误来源共 36 组合通过。无数据库迁移，未修改生产配置；不能消除首次 429 或证明未留存响应头的历史请求一定能恢复。见[验证记录](../.agent/summary/upstream-retry-cooldown-20261104.md)。
- 同步上游重点：保留本地拒绝与真实上游失败的区别、恢复时间传递和协议转换优先级；不要把冷却改成同一请求内长时间等待；保留未展开上游 ID 的来源约束。

### 透传时上游错误体被重包装

- 问题：Anthropic 出站 `TransformError` 把上游任何错误写死成 `api_error`，
  只保留 message，丢掉上游错误体里的其他字段。Claude Code 2.1.266 起会给对话中段
  `role: system` 消息挂
  `output_config`（按轮次 effort，beta `per-turn-control-2026-07-01`），
  sssaiapi 这类中转不认时返回 400，`raw_body` 内附 Anthropic 原文
  `messages.N.output_config: Extra inputs are not permitted`。CLI 只要在错误 message 里
  看到这段原文就会自动去掉该字段重试；经 AxonHub 后原文被吞，CLI 不重试，用户直接看到
  400。透传关闭时 AxonHub 重组请求会丢掉该字段，反而不会触发。
- 上游来源：上游 beta10 与 unstable 均未处理，fork 先行修复，可回馈。
- 行为：`llm.ResponseError` 新增 `RawUpstream`；出站包装器在请求体已透传
  （`PassThroughApplied`）时挂上上游原始 HTTP 错误；Anthropic 入站遇到带 `RawUpstream`
  且为合法 JSON 的错误时按上游状态码原样写回。系统设置「上游错误策略」为 custom 时
  仍以 custom 为准。透传关闭、OpenAI 协议入站、非 JSON 错误体保持原行为。
- 提交：`07099dd4`（`fix(anthropic): 透传时把上游错误体原样回传客户端`）。
- 代码：`llm/model.go`、`llm/transformer/anthropic/inbound.go`、
  `internal/server/orchestrator/outbound.go`。
- 迁移与测试：无迁移；`llm/transformer/anthropic/inbound_test.go`、
  `internal/server/orchestrator/outbound_test.go`、`internal/server/api/chat_test.go`。
  本机 Docker 真机链路（CLI 2.1.266 真实配置 → AxonHub → sssaiapi）验证：透传开时首个
  400 原样回传、CLI 自动重试 200；custom 策略回自定义文案；透传关时首个请求即 200。
- 同步上游注意：`llm/` 是独立模块，上游若改动 `ResponseError` 或 Anthropic 入站
  `TransformError` 需重接；若上游自行实现错误透传，以上游为准并移除本字段。

### 迁移器把 beta10 排在 beta9 之前

- 问题：`datamigrate` 用 Masterminds semver 比较版本，`beta10` 与 `beta9` 作为字母数字
  标识按字符串比较，得到 `beta10 < beta9`。beta8/beta9 实例升到
  `v1.0.0-beta10-fork.N` 后 `system_version` 抬不上去，之后所有 `beta10-fork.N`
  数据迁移被静默跳过；上游自身从 beta9 升 beta10 同样不抬版本。
- 上游来源：上游 beta10 的 `migrator.go` 比较逻辑未变，尚未处理；fork 先行修复，可回馈。
- 行为：`xversion.Parse` 把 `betaN`、`rcN` 拆成 `beta.N`，`beta7-fork.5` 拆成
  `beta.7.fork.5`，只用于比较，存储与展示的版本字符串不变。迁移版本、系统版本与
  构建版本三处比较均改用该函数。
- 提交：`6c07e14e`（`fix(datamigrate): 预发布号按数值比较`）。
- 代码：`internal/pkg/xversion/version.go`、
  `internal/ent/migrate/datamigrate/migrator.go`。
- 迁移与测试：无迁移。`version_test.go` 覆盖 beta6 到 1.0.0 的完整顺序；
  `migrator_test.go` 的 `TestMigrator_Run_NumericPrereleaseOrdering` 覆盖 beta9 系统
  执行 beta10 迁移并抬版本、beta10-fork.1 系统跳过 fork.1 与 beta10。
- 同步上游注意：若上游改为 `beta.10` 式命名或自行修复比较，本函数可退化为无害冗余。
  `internal/server/biz/version.go` 的更新检查仍用原生 semver，未改。

### 排序字段为零值时分页错乱

- 问题：entgql 的 `Cursor.Value` 带 `msgpack:"v,omitempty"`，排序字段值为该类型零值时
  （如 `ordering_weight` 为 0）游标丢掉该值，解码为 nil 后 `entgql.CursorsPredicate`
  退化为只按 id 比较，下一页会重复或漏掉行。表现为渠道页按权重排序、每页 20 条时，
  第一页末尾是权重 0，第二页开头又出现权重 5、10。
- 上游来源：ent/contrib `3625dcc2e035`（本 fork 锁定版本）仍带 `omitempty`，未见修复；
  本 fork 不改依赖，在调用侧绕过。
- 行为：`biz.RestoreZeroCursorValue` 在 `Paginate` 前用排序字段在空实体上取到的零值
  补回 `cursor.Value`（`omitempty` 只省略零值，nil 必然对应零值）。接入
  `ChannelService.QueryChannels`、`Query.channels`、`Query.prompts`（`prompt.order`
  同样默认 0）。默认 ID 排序的 `Field.String()` 为空，跳过不补。渠道页切换排序时重置
  分页游标，避免旧排序下产生的游标被带入新排序。
- 提交：`973928e3`（`fix(channels): 修复排序值为零时游标分页错乱`）。
- 代码：`internal/server/biz/cursor.go`、`internal/server/biz/channel_query.go`、
  `internal/server/gql/ent.resolvers.go`、`frontend/src/features/channels/index.tsx`。
- 触发条件：只在某页最后一行的排序值为零时触发，与 tab 无关。「全部」若带权重的渠道
  不少于 20 个，第一次翻页落在非零权重上看起来正常，翻到零权重之后的下一页同样出错；
  分类 tab 带权重渠道少，第一次翻页就出错。
- 迁移与测试：无迁移；`internal/server/biz/channel_query_test.go`
  （`TestChannelService_QueryChannels_OrderingWeightZeroCursor` 与
  `TestChannelService_QueryChannels_VendorTabZeroCursor`，游标经
  `MarshalGQL`/`UnmarshalGQL` 往返以复现，后者同时覆盖「全部」与分类 tab 逐页遍历）。
- 同步上游注意：若上游 entgql 去掉 `omitempty`，该绕过变为无害冗余，可移除；若新增按
  可为零值字段排序的分页入口，需同样接入。beta10 仍锁定 `3625dcc2e035`，
  `ent.resolvers.go` 的 `Paginate` 调用点未增加，无需改动。

### Provider 模型成本可为空

- 归属：修正上游模型目录解析；上游 beta10 的 `providerModelSchema.cost` 仅允许缺省、
  不接受 `null`，与 fork 的模型权威定价功能无关。
- 行为：模型目录中的 `cost` 可以缺失或为 `null`，远程拉取和内嵌快照的 provider 数据均可解析；
  不改变渠道价格的存储格式。
- 提交：`d4aa15c7`（`fix(models): 允许提供商成本为空`）。
- 代码：`frontend/src/features/models/data/providers.schema.ts`。
- 迁移与测试：无迁移；无专用测试。

### 上游模型价格时间戳修复回补

- 问题：上游保存渠道模型价格时使用 `time.Now()`，可能使 SQLite 持久化带 monotonic
  后缀的 `updated_at`，导致后续乐观锁更新无法匹配。
- 上游来源：`86eac3a7`（PR #2257）。
- 提交：`4896d9d6`（`fix(channels): 统一模型价格时间戳`）。
- Fork 适配：将上游 beta9 数据清理适配为 `v1.0.0-beta7-fork.1`；仅清理 SQLite，
  PostgreSQL 跳过不适用的文本处理。
- 代码：`internal/server/biz/channel_price.go`、
  `internal/ent/migrate/datamigrate/`。
- 上游 beta10：上游 `v1.0.0-beta9` 数据迁移已合入，包含同一 SQLite 清理，另加
  `settings.providerQuota` 清理，`e4bf324d` 起同样跳过 PostgreSQL。它与 `fork.1`
  同时注册，顺序 `fork.1` → `beta8` → `beta9`，两者对 `updated_at` 的清理幂等。
  `fork.1` 作为已发布迁移保持不变；其测试 helper 改为 `fork` 前缀，避免与
  `v1.0.0-beta9_test.go` 重名（`7fdbd2ae`）。
- 测试：
  `internal/ent/migrate/datamigrate/v1.0.0-beta7-fork.1_test.go`。

## 正则关联版本优先（2026-11-10，纳入 beta12-fork.5）

- 新增 `ModelAssociation.preferLatestVersion`，沿用 settings JSON，无新增数据库迁移。三种正则关联按 `version` 数字段在单渠道单规则内排序；保持旧配置默认关闭和既有权限、重试、续聊约束。
- 归属：`internal/server/biz/model_association_order.go`、`internal/pkg/xregexp/match.go`、`internal/server/orchestrator/candidates.go`、GraphQL 模型定义及前端模型关联编辑器。同步上游时核对字段读写、匹配引擎及关联缓存标识。
- 固定目标的正则注册模型可以复用关联缓存；`channel_request` 继续按请求解析。新增字段纳入缓存标识，不建立按任意请求 ID 增长的缓存。
- 已有定向验证覆盖排序、无效版本、缓存复用与失效、请求 ID 隔离和设置保存回读；独立审查修复局部告警、批量零匹配保存与错误详情三项 P2；真实本地前后端完整弹窗保存回读、批量保存和390×844窄屏验收通过，未调用真实供应商。详见[复审记录](../.agent/summary/model-version-priority-review-20261110.md)。


### v1.0.0-beta12-fork.5 发布与双机更新

- 2026-11-10 已正式发布并完成云悠、泉哥更新。固定源码 `6aec4906ae2baa014b5f1615e2b3b02b1fe1aa2e`，同源码 Test／Build／Lint／Govulncheck 成功，[发布任务](https://github.com/Syh1906/axon-hub/actions/runs/42749047517)成功。`minimumReleaseNumber=5`，双架构镜像和唯一附件 release.json，不发布二进制下载包；详见[更新说明](../.github/release-notes.md)。
- 升级新增分组渠道展示、请求采用执行、归档费用版本三个字段，渠道名称索引放宽为非唯一，保留配置对象 ID；两台实际 PostgreSQL 已核对。无新 data migration，不保证已有同名或新版配置可直接退回旧镜像。
- 两台固定摘要 `sha256:0023c78f78883ca62ba9857985c72a02d1585b9ca67957927d7ef5643af8ef00`；分别在新加坡时间 11:30:42、11:31:28 完成。应用重建加健康等待为 6.543／7.025 秒，不等于逐请求中断实测。内外健康、版本、源码、初始化、31 项首页资源和匿名 401 通过；重启计数 0，启动仅见本轮预期匿名 401。
- 数据库及其他容器不变，配置仅替换镜像，本轮临时副本已删除；不备份数据库，暂留最近旧版 fork.4 镜像。未复测登录后页面、真实供应商计费及长期负载。空正文超时按用户要求暂略，未修改代理诊断。过程与收据见[发布记录](../.agent/summary/release-beta12-fork5-20261110.md)。
