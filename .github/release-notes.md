# v1.0.0-rc1-fork.38

- 项目「用量统计」和管理区「消耗排行榜」支持从后台已发布的完整榜单读取「全部」。首次准备显示天数，补账期间仍可查看上一版及其截止时间，分页和 Excel 使用同一版本。
- 默认由后台准备累计数据，页面继续使用日期汇总。可分别切换全站渠道消耗、项目用量及其他管理榜单，也可单独退回日期汇总。需要暂停累计维护时可设置 `consumption.pause_rollup_maintenance: true` 并重启。配置说明见 `docs/zh/development/consumption-statistics.md`。
- 从 fork.37 升级时自动建立三张累计表，并在 `statistics_revisions` 增加可空的 `metadata_versions`。MySQL 的相关时间列改为 `DATETIME(6)`。若需换回 fork.37 镜像，请先关闭旧版自动迁移（`db.disable_auto_migration: true`）以保留新结构。
- 隔离库 69 万笔请求逐实体、逐模型对账通过。新账在本地 PostgreSQL 每秒 40 笔的样本中，两页首次读到的 P95 均在 31 秒以内。个别刷新窗口的入账 P95 仍有波动，切读应结合本站负载观察。

本次正式版提供 Linux amd64、arm64 镜像及固定镜像摘要清单 `release.json`。
