# v1.0.0-rc1-fork.50

- 调用方可以发送 `X-Billing-Transaction-Id`，再用原 API Key 查询 `GET /v1/billing/receipts/{correlation_id}`。回执只返回最终采用的执行用量。收到 `confirmed=false` 时请稍后补查，避免再次提交生成请求。
- 带交易编号的请求优先选择同级、同优先级的原生协议渠道。上游可能已执行时停止自动重试。并发备用请求默认关闭。
- `GET /v1/models?include_protocols=1` 可查询聊天型号的协议、使用条件和基础报价。

精简正式版提供 Linux amd64、arm64 镜像和固定摘要清单 `release.json`。升级前请备份数据库并预留创建索引的时间。启动时将为 `requests` 增加 `correlation_id`、为 `usage_logs` 增加 `execution_id`，两列均可为空。请求表还会新增按 API Key 和交易编号去重的唯一索引。回退前请先停用依赖交易回执的调用方功能并核对未结算请求。
