# 独立维护、同步上游与发版

## fork.37 后台字体本地加载（2026-12-09）

12 月 9 日 15:51:30（新加坡时间），[fork.37 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.37)从提交 `001f96f2113e5e4241affdd3d6ad78738ae4abdd` 发布。维护分支的测试、构建、静态检查和 Go 漏洞检查通过。发布流程在 PostgreSQL 17 上验证镜像启动。`release.json` 记录了 Linux amd64、arm64 镜像及固定摘要 `sha256:03923702d76798418c9d56bf94ce95156d961b60697cd84aa157df53775ae29e`。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/48253411777) · [发布流程](https://github.com/Syh1906/axon-hub/actions/runs/48254569504)

两站依次从 fork.36 更新。下表时间为新加坡时间。在途样本取自切换前 30 分钟内创建且切换时仍在等待或处理的请求。新请求统计从本机恢复健康起算，至各站复核时间为止。

| 站点 | 本机恢复健康 | 应用重建至健康 | 切换时在途及验收结果 | 复核时间 | 恢复后新请求 |
| --- | --- | ---: | --- | --- | --- |
| 云悠 | 15:53:49 | 7.346 秒 | 6 条，3 条取消、3 条失败 | 15:57:48 | 59 条完成、5 条处理中、1 条取消、1 条失败 |
| 泉哥 | 15:57:13 | 8.284 秒 | 7 条，7 条取消 | 15:57:50 | 22 条完成、11 条处理中 |

在内置浏览器的临时标签页中屏蔽 Google Fonts，再查看两站浅色 Claude 主题的生产请求列表。英文渠道名实际使用 Inter，模型名和价格实际使用 JetBrains Mono。每站的两份 WOFF2 均由本站返回 HTTP 200，字体文件及两份许可证的 SHA-256 均与发布所用依赖匹配。原有浏览器偏好保持。[字体设置说明](../faq/faq.md)

两站本机和公网均返回发布提交，每站核验 34 项首页资源。匿名模型与管理接口返回 401，跨域预检通过。两站 PostgreSQL 持续运行，应用配置已核对，临时配置副本已清理。两站保留 fork.36 镜像用于回退，本次升级无需数据库迁移，未创建数据库备份。

## fork.36 可配置的上游回复规则（2026-12-09）

12 月 9 日 14:54:18（新加坡时间），[fork.36 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.36)从提交 `9376544f29871d27d13072e3626a9f0ca4113b3a` 发布。维护分支的测试、构建、静态检查和 Go 漏洞检查全部通过。发布清单 `release.json` 包含 Linux amd64、arm64 镜像，固定摘要为 `sha256:21b0b7e99c5334a6d4536eaaee1d2d6e0c72a964e283feb593b7017576a49282`。发布流程已在 PostgreSQL 17 上验证启动。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/48245219067) · [发布流程](https://github.com/Syh1906/axon-hub/actions/runs/48246406773)

云悠和泉哥先后从 fork.35 更新。下表使用新加坡时间，在途请求统计范围是切换前 30 分钟内创建且仍在处理或等待的请求。

| 站点 | 本机恢复健康 | 应用重建至健康 | 切换前在途数 | 这些请求在验收时的状态 |
| --- | --- | ---: | ---: | --- |
| 云悠 | 14:55:41 | 7.804 秒 | 0 | 无 |
| 泉哥 | 14:56:29 | 8.043 秒 | 5 | 1 条完成、4 条取消 |

两站本机和公网均报告发布提交。每站完成了 34 项首页资源和回复规则模块检查，匿名模型及管理接口返回 401，跨域预检通过。复核时，云悠、泉哥恢复后新建的请求中分别已有 14 条、15 条完成。两站 PostgreSQL 持续运行，配置核对通过，临时配置副本已清理，保留 fork.35 镜像用于回退。本版无需数据库迁移，升级期间未创建数据库备份。

本次部署沿用两站的业务配置。管理员可在全局或指定渠道加载 Gemini 停用通知示例，按需测试样本，保存规则后开始拦截。拦截行为已用本地样本验收。[回复规则配置指南](../guides/channel-management.md#拦截上游当作正常回复发送的错误)

## fork.35 渠道余额刷新（2026-12-08）

12 月 8 日 11:09:41（新加坡时间），[fork.35 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.35)由提交 `f465459e2f3f3f840c578e5ac8b7fbd112a81584` 发布。维护分支测试、构建、静态检查和 Go 漏洞检查通过。发布产物为 Linux amd64、arm64 镜像和 `release.json`，镜像已在 PostgreSQL 17 环境验证启动。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/47974376734) · [发布流程](https://github.com/Syh1906/axon-hub/actions/runs/47975407870)

云悠和泉哥依次从 fork.34 切换到固定摘要 `sha256:832bf9404efd19d3dbe92ec8ae60d2230dff0fd85a55d48624c6533d7b993b36`。切换前采样最近 30 分钟内仍在途的请求，恢复后统计新创建的请求。下表时间均为新加坡时间。

| 站点 | 本机恢复健康 | 应用重建至健康 | 切换前在途数 | 这些请求在验收时的状态 | 验收时间 | 恢复后新请求的状态 |
| --- | --- | ---: | ---: | --- | --- | --- |
| 云悠 | 11:11:27 | 7.151 秒 | 0 | 0 条 | 11:12:12 | 0 条 |
| 泉哥 | 11:13:03 | 7.330 秒 | 6 | 5 条取消、1 条完成 | 11:13:19 | 4 条完成、5 条处理中 |

两站本机与公网健康接口均返回发布提交，分别核验 34、34 项首页资源。匿名模型和管理接口均返回 401，跨域预检通过。配置和 PostgreSQL 容器保持，临时配置副本已清理，保留 fork.34 镜像用于回退。本版无需数据库迁移，部署期间未创建数据库备份。渠道余额查询已在本地通过真实管理接口和模拟上游验收；生产验收使用健康检查和自然流量。

## fork.34 请求中断与会话解绑（2026-12-07）

12 月 7 日 11:58（新加坡时间），[fork.34 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.34)发布。源码为 `8cc0fe5422bf953fba30962d1c593dfd30399ce8`。分支全量测试、构建、静态检查和 Go 漏洞检查通过。发布流程完成 Linux amd64、arm64 镜像构建及 PostgreSQL 17 启动验证。两站从 fork.33 切换至同一固定摘要 `sha256:1c89fd3a0f7e5f2cc37d10bda267327f16662081d591d93d9cefc336c19cac6d`。[分支测试](https://github.com/Syh1906/axon-hub/actions/runs/47744340621) · [发布流程](https://github.com/Syh1906/axon-hub/actions/runs/47745217778)

| 站点 | 本机恢复健康 | 应用重建至健康 | 切换前采样的在途请求及随后状态 | 恢复后至验收时的新请求 |
| --- | --- | ---: | --- | --- |
| 云悠 | 12:01:42 | 7.734 秒 | 0 条 | 截至 12:04:58 未观察到新请求 |
| 泉哥 | 12:07:09 | 9.492 秒 | 16 条中 2 条完成、12 条取消、2 条失败 | 截至 12:07:36，8 条完成、9 条处理中 |

两站公网与本机均返回发布提交，各有 34 项本站首页资源可访问，未登录访问管理接口均返回 401。两站 PostgreSQL 均持续运行，可空的新字段已建立，抽查的升级前记录仍为空。泉哥切换后已有 25 条新记录写入路由线程字段。两个操作的效果已在隔离环境用真实管理接口验证，生产验收使用自然流量。临时配置副本已清理，保留 fork.33 镜像。若回退，请先关闭旧版自动迁移以保护新增字段。本次未创建数据库备份。[变更日志](../../../CHANGELOG.md)

2026-12-03，云悠和泉哥已从 fork.32 升级至 [fork.33 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.33)。本版支持按当前排行榜范围导出 Excel，并缩短历史渠道榜首次计算时间。两站的镜像摘要、恢复健康耗时和在途请求结果见[部署台账](../../fork-maintenance.md#rc1-fork33-排行榜-excel-导出与历史渠道榜提速2026-12-03)。

2026-12-03，云悠和泉哥已从 fork.31 升级至 [fork.32 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.32)。本版保留已删除渠道的历史消耗，改进上游余额及今日用量刷新。两站的运行版本、镜像摘要、账单抽查和切换期间请求结果见[部署台账](../../fork-maintenance.md#rc1-fork32-已删除渠道的历史消耗与上游余额刷新2026-12-03)。

2026-11-30，云悠和泉哥已从 fork.30 快照升级至 [fork.31 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.31)，两站均运行修复 Sub2API 中断计费的提交 `3cf98a63`。[固定镜像摘要与双站验收](../../fork-maintenance.md#rc1-fork31-中断请求结算浏览器内存与后台刷新2026-11-30)

2026-11-29，云悠和泉哥已从 fork.29 更新至 [fork.30 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.30)。两站用量统计和消耗排行榜的本周、本月、全部均已显示数据；从全部切回本周为 0.28～0.33 秒。泉哥首次打开部分周期超过 15 秒。[逐站计时与部署记录](../../fork-maintenance.md#rc1-fork30-用量周期切换渠道今日用量与旧账补算2026-11-29)

2026-11-28，云悠、泉哥均从 fork.28 更新至 [fork.29 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.29)。两站使用同一固定镜像摘要，请求日志页的加载、手动刷新和翻页通过生产验收。[部署与计时记录](request-log-diagnostics.md#双站上线与请求页实测)

2026-11-26，云悠和泉哥均从 fork.27 更新至 [fork.28 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.28)。本版统一请求计费显示，支持用量统计双成本对账，无需数据库迁移。两站的运行版本、镜像摘要、在途请求结果和旧账抽查见[维护台账](../../fork-maintenance.md)。

2026-11-25，云悠和泉哥均从 fork.26 升级至 [fork.27 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.27)。两站已核对新增的密钥和分组全局倍率字段，并各抽查一笔升级前的用量与金额。切换时的在途请求结果、验收范围和回退条件见[维护台账](../../fork-maintenance.md)。

2026-11-24，云悠和泉哥均已升级至 [fork.26 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.26)。本版优化 Responses WS 连接复用，更新密钥渠道倍率展示和 Codex 模型目录。从 fork.25 升级无需数据库迁移。切换耗时、在途请求结果和验收范围见[维护台账](../../fork-maintenance.md)。

2026-11-24，云悠、泉哥从 fork.24 更新至 [fork.25 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.25)。两站已核对新增的渠道倍率表、计费字段、索引与各一笔旧用量。应用重建至健康分别用时 6.855 秒和 42.433 秒。切换期间的请求结果及回退条件见[维护台账](../../fork-maintenance.md)。

2026-11-24，云悠、泉哥已部署 [fork.24 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.24)。本次对齐个人和分组用量页的请求日志刷新，无数据库迁移。固定镜像摘要、双站恢复健康时间和业务请求采样见[维护台账](../../fork-maintenance.md)。

2026-11-23，云悠、泉哥依次更新至 [fork.23 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.23)，两站均已验证归档请求索引生效。重建耗时和切换期间的请求结果见[维护台账](../../fork-maintenance.md)。

2026-11-23，泉哥、云悠依次更新到 [fork.22 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.22)。云悠向泉哥的直连 HTTP 渠道已启用跨请求字典压缩。固定摘要、切换窗口和生产观测见[维护台账](../../fork-maintenance.md)。

2026-11-22，云悠和泉哥已部署 [fork.21 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.21)。后台支持上游协议自动择优和请求压缩默认设置，原有固定端点继续优先。双架构镜像摘要、健康检查及切换窗口的请求状态见[维护台账](../../fork-maintenance.md)。

2026-11-21，云悠和泉哥均已更新到 [fork.20 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.20)。请求日志和 API 密钥用量明细分别展示发送档位与计费档位。本版无需数据库迁移，两站的健康检查、在途请求和上线后验证见[维护台账](../../fork-maintenance.md)。

2026-11-21，云悠、泉哥均已更新到 [fork.19 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.19)。本版为慢速大请求自动比较连接协议。两站的镜像、健康检查和切换期间请求状态见[维护台账](../../fork-maintenance.md)。

2026-11-21，云悠、泉哥已部署 [fork.18 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.18)。两站完成会话与思考预算迁移，圆圆端点启用了 HTTP/1.1 长连接及请求压缩。切换时间、在途请求和业务验证见[维护台账](../../fork-maintenance.md)。回切 fork.17 前须按[更新日志](../../../CHANGELOG.md)保护已回填数据。

2026-11-21，云悠和泉哥已更新至 [fork.17 精简正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.17)。两站的版本、镜像摘要、数据库结构和模型卡验收见[部署台账](../../fork-maintenance.md)。

2026-11-20，[rc1-fork.16 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.16) 已通过精简工作流发布并部署至云悠和泉哥。两台本机及公网验收通过。切换时段的请求状态见[部署记录](../../fork-maintenance.md)。

所有发版以本仓库维护分支及该分支最新已发布版本为基线，按当前基线递增 fork 序号。普通发版只核对本仓库分支、标签、发布清单和既有上游来源记录。只有明确要求合并或同步上游时，才单独执行下文的上游合并流程。

2026-11-20，[rc1-fork.15 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.15) 已从本仓库 fork.14 发布并部署至云悠、泉哥。两台均保持官方 Codex 源码为活动目录，版本、健康和资源检查通过。[部署记录](../../fork-maintenance.md)

2026-11-19，[rc1-fork.14 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.14) 已通过精简工作流发布，云悠和泉哥均已更新并通过内外验收。镜像摘要、切换时间及验证范围见 [Fork 维护台账](../../fork-maintenance.md)。

2026-11-19，[rc1-fork.13 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.13) 通过精简工作流发布。云悠和泉哥均已更新至同一固定摘要并通过内外验收。切换时刻、在途请求及首字收益的验证范围见 [Fork 维护台账](../../fork-maintenance.md)。

2026-11-19 发布的 [rc1-fork.12 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.12) 已部署至云悠和泉哥。两机均核对了公网版本、源码提交和镜像摘要。实际切换时间和验收记录见 [Fork 维护台账](../../fork-maintenance.md)。

2026-11-18：[rc1-fork.11 正式版](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.11) 已通过精简工作流发布，云悠和泉哥均从 fork.9 更新至该版，内外健康及版本核对通过。源码为 `0c87d028cceaa9d88fdf5e1a25dceb898544b9e2`，仅提供双架构镜像和 `release.json`。固定摘要、切换时间及验收边界见 [Fork 维护台账](../../fork-maintenance.md)。以下为历史状态。

2026-11-17：当前正式版及云悠／泉哥运行版本为 [v1.0.0-rc1-fork.9](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.9)，源码 `e5d3f1e84e70761a12bd4515d274fae3e345e8ce`。[精简发布 44063632868](https://github.com/Syh1906/axon-hub/actions/runs/44063632868)及同提交 Test／Build／Lint／Govulncheck 全部通过，正式/latest，仅双架构镜像与 `release.json`。翻译刷新修复和浏览器语言默认已上线；两机共 5 个老账号迁移为 `auto`，权限和更新时间保持，后续手选继续保留。

两机内外健康、版本／提交、页面资源、语言迁移和配置保持检查通过，重建及健康等待分别 6.818／7.172 秒。泉哥切换窗口内，云悠 1 条转发流中断失败并出现重试，之后同渠道已有 16 次成功执行，不是零中断部署。生产使用者原始报错现场及全部翻译插件尚未复验。未创建数据库备份，本轮远端临时文件已清理，旧 fork.8 镜像保留；仅换回旧镜像不能恢复迁移前语言偏好。固定摘要与验收边界见 [Fork 维护台账](../../fork-maintenance.md)和[本轮记录（本地）](../../../.agent/summary/release-rc1-fork9-20261117.md)。以下保留历史状态，不代表当前运行版本。

2026-11-17：当前正式版及云悠／泉哥运行版本为 [v1.0.0-rc1-fork.8](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.8)，源码 `100e0c3b75bfabeef92793eea1507bccf233c6a9`。[精简发布 44018089295](https://github.com/Syh1906/axon-hub/actions/runs/44018089295)及同提交 Test／Build／Lint／Govulncheck 全部通过，仅双架构镜像与 release.json。性能优化无新增结构或迁移；两机健康、版本、页面资源、配置及结构保持验证通过，重建及健康等待分别 6.577／7.345 秒。

泉哥切换窗口出现 3 条跨机转发请求的重试告警，随后同渠道恢复成功；另有上游 `invalid_encrypted_content` 失败尚未定因。浏览器无登录态，生产统计页面延迟未验，不把基本健康视为性能已验收。未创建数据库备份，两机本轮配置副本及临时进程已清理，旧 fork.7 镜像暂留。详见 [Fork 维护台账](../../fork-maintenance.md)和[本轮记录（本地）](../../../.agent/summary/release-rc1-fork8-20261117.md)。以下保留历史状态。


2026-11-17：当前正式版及云悠／泉哥运行版本为 [v1.0.0-rc1-fork.7](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.7)，源码 `6a2788f5ca84c8c9b15035dd169221808e71190f`。[精简发布 43927183251](https://github.com/Syh1906/axon-hub/actions/runs/43927183251)及同提交 Test／Build／Lint／Govulncheck 全部通过，仅双架构镜像与 release.json。两机完成统计新表／字段升级，内外健康、页面资源、配置保持检查通过；重建加健康等待分别 6.690／10.264 秒。泉哥切换窗口影响云悠的 3 条转发请求，窗口后同渠道恢复成功，不宣称零中断。

本轮临时配置副本及部署进程已清理，未创建数据库备份；旧正式 fork.6 镜像暂留。固定摘要、CI、迁移与自然流量证据见 [Fork 维护台账](../../fork-maintenance.md)和[本轮记录（本地）](../../../.agent/summary/release-rc1-fork7-20261117.md)。以下段落保留历史状态，不代表当前版本。

2026-11-15：当前正式版及云悠／泉哥运行版本均为 [v1.0.0-rc1-fork.6](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.6)，源码 `269412f52dd18ac31ef113f9018752c251316329`。[精简发布 43639889595](https://github.com/Syh1906/axon-hub/actions/runs/43639889595)与同提交 Test／Build／Lint／Govulncheck 全部通过；`prerelease=false`、`publishBinaries=false`，仅双架构镜像及 `release.json`，无新增迁移或必填配置。两台依次更新、基础验收及短时自然流量观察通过，应用重启数 0，数据库和既有配置保持。

云悠／泉哥重建与健康等待分别 6.797／7.511 秒；观察约 477／264 秒时分别 37／52 条自然请求完成，没有失败请求，另有取消和处理中请求。实际观察到自动试扩容及无收益回收，尚不能证明长期性能改善或原慢请求问题全部消除。两机旧临时快照镜像及云端三个镜像包版本／三个附件已[精确退役](https://github.com/Syh1906/axon-hub/actions/runs/43641274709)，保留 fork.5 正式回退镜像。临时配置副本和部署工具已清理。源码、摘要与详细边界见 [Fork 维护台账](../../fork-maintenance.md)及[本轮部署记录（本地）](../../../.agent/summary/release-rc1-fork6-20261115.md)。以下保留历史记录，不代表当前运行版本。

历史临时部署（2026-11-14，已于 fork.6 退役）：连接池恢复源码 `641410e9` 已通过[快照工作流 43605316825](https://github.com/Syh1906/axon-hub/actions/runs/43605316825)，云悠完成约 100 秒观察后，泉哥使用同一固定摘要更新；两台均通过基础验收。当时运行版本为 `v1.0.0-rc1-fork.5+snapshot.641410e9916d.43605316825.1`，没有创建新 tag／Release，当时正式版本仍为下述 fork.5。见[快照部署记录](../../../.agent/summary/snapshot-connection-20261114.md)。

历史正式版 `v1.0.0-rc1-fork.5`（2026-11-14），大请求分段超时与图片保真优化已完成精简正式发布及云悠／泉哥更新。仅双架构镜像与部署清单，无新增数据库迁移或必填配置；同提交云端检查、镜像启动及双机基础验收通过。泉哥切换窗口曾使一条云悠转发请求收到 502，后续同一路径恢复成功；不宣称零中断。来源、摘要及结果以 [Fork 维护台账](../../fork-maintenance.md) 为准。

历史 `v1.0.0-rc1-fork.4` 的统计加载优化新增可重建统计汇总表，首次历史回填仍有等待。当时泉哥切换命令中断后已恢复，容器运行空档约 6 分 2 秒；这不是本次 fork.5 切换结果。下述 fork.2 段落同样保留其当时验收记录，不能当作当前运行版本。

历史正式版 [v1.0.0-rc1-fork.2](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.2)（2026-11-11），源码 `1c0a65a093f9c356f0005e8b59e13f2c16ffd0ff`。同提交 Test／Build／Lint／Govulncheck 通过，[精简发版 42989955513](https://github.com/Syh1906/axon-hub/actions/runs/42989955513) 成功，正式/latest，仅 amd64／arm64 镜像及 `release.json`。[更新说明](../../../.github/release-notes.md)覆盖后台读取优化、失败定位与快照退役校验修复；相对 fork.1 无后端运行代码、schema/data migration 或依赖变更。

固定镜像摘要为 `sha256:201ff56eb572b667d786825a3f240f05b2ccd730c4b1dc95e002c16e58cf217f`，清单 SHA-256 为 `d1fb3fa182e875827747adeb0367b13716a5c2c9dc44846c64e8ad6fd8cf6f36`。云悠／泉哥分别于新加坡时间 16:58:14／16:59:51 完成基础部署验收；重建及健康等待 6.393／6.960 秒，不等于实测逐请求中断。双机内外健康、版本/提交、初始化、34 项首页资源及匿名鉴权通过；数据库结构摘要、渠道/模型/项目/Key编号集合保持，系统版本更新为 fork.2。

仅更新应用，其他容器、环境、资源、挂载、代理和配置摘要保持，泉哥当天调整的应用 8 GiB／数据库 2 GiB 额度保留。未创建数据库备份，临时配置副本及部署工具已清理，旧正式镜像保留。短时自然流量：云悠 6 完成、1 处理中；泉哥 4 完成、1 取消、6 处理中，采样未见失败或正文超时日志，不构成长时间无故障证明。未复测登录后全部页面、收费供应商、WS端到端或长期负载；历史空正文传输及供应商兼容问题仍未定因／未解决。

本仓库为 Syh1906/axon-hub。beta12 起直接同步原始上游 looplj/axonhub；
ChouUn/axon-hub 是保留历史与功能的继承 fork。应用在 GitHub Actions 构建，镜像保存在 GitHub GHCR，二进制包和
部署清单保存在 GitHub Releases；不需要 Docker Hub 账号。自 `.syh.8` 起默认仅发布双架构镜像与部署清单，跨平台下载包由配置显式开启。

多台生产机各自使用 PostgreSQL、配置和数据卷，按维护记录分批升级。
当前生产更新沿用已有运维项目；私有部署仓库
[axon-hub-ops](https://github.com/Syh1906/axon-hub-ops) 是独立的部署实现，
不是正式发布或快照部署的必需前提。具体主机信息只保存在私有运维资料中。

最新正式版本、源码提交、发布工作流与产物核验结果统一记录在
[Fork 维护台账的发布条目](../../fork-maintenance.md#github-独立发布与两层上游追溯)。
该记录表示应用已发布；生产机是否完成升级以部署仓库的记录为准。

## 分支与来源

| 对象 | 职责 |
| --- | --- |
| origin | Syh1906/axon-hub，自己的代码和发布 |
| upstream | ChouUn/axon-hub，继承 fork 历史与可选补丁来源 |
| original-upstream | looplj/axonhub，直接同步的 release 基线 |
| release/v1.0.x | 自己的长期维护分支 |
| feature/*、fix/* | 二开功能与修复 |
| codex/sync-original-* | 合入原始上游 release 的临时分支 |

从自己的维护分支创建同步分支，再 merge 原始上游的发布 tag。
已发布分支保持连续历史，不 rebase、强推或用上游分支覆盖自己的功能。

首次配置远程时先检查 git remote -v；以下添加命令只在相应名称不存在时执行：

    git remote add upstream https://github.com/ChouUn/axon-hub.git
    git remote add original-upstream https://github.com/looplj/axonhub.git

GitHub CLI 在 fork 中可能默认选择父仓库。对自己的 PR/Release 操作显式传
`--repo Syh1906/axon-hub`；本机也可执行 `gh repo set-default Syh1906/axon-hub`
固定当前 checkout 的默认目标。发布工作流显式使用当前仓库，不向父仓库写入。

## 三层版本与发布清单

release.config.json 保存仓库、发布分支、直接上游 tag/提交、原始上游 tag/提交，以及独立的 prerelease 和 publishBinaries 布尔值。
publishBinaries 为 false 时跳过 GoReleaser 及其前端依赖安装、各平台下载包、校验和与配置 schema 附件，仅保留镜像和 release.json；true 时仍走原完整下载包流程。选择在打新 tag 前写入配置，不能通过重跑修改已公开的版本。
镜像发布仍执行测试、双架构构建与临时 PostgreSQL 启动检查。构建和推送都在 GitHub 云端进行，不在本地打包，也不导出镜像 tar；Docker 构建上下文排除设计图、验收目录和本地演示数据。
仅镜像版本不支持原生二进制下载升级，安装脚本不会获得对应包；此类用户应保留原版或等待明确启用下载包的新版本。GitHub 自动生成源码归档不属于重复构建产物。
当前工作分支的原始基线是 looplj 的 v1.0.0-rc1，对应 d2935453（已发布 rc1-fork.1）；
历史继承 fork 基线是 ChouUn 的 v1.0.0-beta10-fork.7，对应 b205ae8e；beta10 原始基线为 939b2bc0。

beta12 之后自己的版本采用 <原始上游 tag>-fork.N：

| 场景 | 版本示例 |
| --- | --- |
| beta12 基线首次发布 | v1.0.0-beta12-fork.1 |
| 同一原始基线继续二开 | v1.0.0-beta12-fork.2 |
| 后续合入其他 fork 的选定补丁 | v1.0.0-beta12-fork.3 |
| 原始上游将来发布 beta13 并完成合并（示例） | v1.0.0-beta13-fork.1 |

历史 `.syh.N` 仍可读取和追溯，但不再新增。原始上游变更后从 fork.1 开始递增，
同一原始基线内严格递增，不得覆盖或移动已发布 tag。发布工作流只接收带 `-fork.N` 的 tag。

xversion.Parse 供升级检查和数据迁移共同使用，保证下列顺序：

    beta12 < beta12-fork.1 < beta12-fork.2 < beta13 < beta13-fork.1

以上省略共同的 v1.0.0- 前缀。不要改成会越过未来上游迁移的独立大版本。
新增自己的数据迁移使用其首次发布的完整 `-fork.N` 版本；保持所有已发布迁移不可变，
同时核对直接上游和原始上游新增迁移。程序当前用整体系统版本判断数据迁移执行，
因此新迁移必须晚于已部署版本，不能在旧版本号下补迁移。

Release 附件 release.json 包含 schemaVersion、version、repository、commit、
upstream、originalUpstream、inheritedFork、image、platforms 和 runURL。image 固定多架构摘要，
例如 ghcr.io/syh1906/axon-hub@sha256:…；tag 只用于标记版本，部署以摘要为准。

## 合入原始上游

先核对目标 release tag 的真实性，并对照 [beta12 合并台账](../../fork-maintenance.md#v100-beta12原始上游合并目标-beta12-fork1)。以下用尚未确认发布的 beta13 作为操作示例：

    git switch release/v1.0.x
    git fetch original-upstream tag v1.0.0-beta13
    git switch -c codex/sync-original-beta13
    git merge --no-ff --no-commit v1.0.0-beta13

合并保留两条父历史。beta12 的合并提交为 `50bc66fa`，后续通过原始上游 tag 比较新增范围，不重新重放 beta10 的全部 fork 改动。

1. 逐项核对 [Fork 维护台账](../../fork-maintenance.md)，处理冲突并保留仍有效的自有功能。
2. 检查原始上游新增表结构迁移、数据迁移与已有 fork 迁移、配置和缓存变化；
   新上游迁移不能因为自己的版本编号被跳过。
3. 更新 release.config.json 的 upstream 和 originalUpstream，inheritedFork 保留继承来源。
   用 git rev-parse '<tag>^{commit}' 取得提交号，不根据版本名猜测。
4. 更新 .github/release-notes.md，列出新增功能、数据库/配置变化、支持的升级路径、
   真实验收结果及回退条件；同步维护台账。
5. 运行相关检查。PR 和分支 CI 执行检查；正式发布核对同一提交在维护分支上的成功 Test 记录，不重复运行测试。
6. 推送同步分支并创建 PR，审阅后合回自己的维护分支，再独立打 fork.N tag。

同步上游不会自动发版或部署。不要使用 git push --mirror 或把所有历史 tag 一次推到 origin。

## 首次启用 GitHub 发布

1. 在本仓库 Actions 中启用 fork 的工作流。
2. 确认仓库策略允许 GITHUB_TOKEN 写 contents 和 packages，能够创建 Release、
   推送本仓库镜像。不需要复制或提供个人明文令牌。
3. 首次镜像发布后，在 GitHub Packages 核对来源仓库与可见性。
   公开镜像无需生产机登录；私有镜像需在各生产机预先配置只读拉取权限。
4. 原始上游的 Helm 工作流仍只对原作者仓库运行；本 fork 停用旧的每日 unstable 镜像，
   模型目录定时同步也只在原始上游运行。需要引入目录变化时按正常同步和发版流程处理。
5. 二进制继续沿用上游 GoReleaser 构建；移除向上游 Homebrew 仓库写入的步骤。
   安装、升级脚本及程序内更新检查指向 Syh1906/axon-hub。

检查项的分支触发仍覆盖 release/**。项目禁止未经明确请求在本地额外运行 lint/build，
该约束不因文档示例或配置修改而消失。

## 发布一个版本

先更新本次发布说明并推送维护分支，等待该提交的 Test 成功，再创建 tag。发布流程按完整提交号、维护分支和 push 事件读取最新测试记录；缺失、未完成或失败时停止发布，不自动重跑。以下是首次发布示例，不是自动执行指令：

    git tag -a v1.0.0-beta12-fork.1 -m "release: v1.0.0-beta12-fork.1"
    git push origin v1.0.0-beta12-fork.1

工作流顺序：

1. 检查 tag 编号、仓库、维护分支包含关系及直接上游基线。
2. 复用同一提交的维护分支 Test，覆盖两个 Go 模块、前端单元测试和发布脚本测试，发布摘要记录原测试地址。
3. 在 amd64、arm64 原生执行器构建同一源码并写入版本和提交号；
   推送各架构镜像，合成 ghcr.io/syh1906/axon-hub 的版本镜像。
4. 拉取固定摘要的镜像，连接临时 PostgreSQL 17，做启动和自报版本检查。此检查不代表生产数据升级或业务验收。
5. publishBinaries=true 时由 GoReleaser 构建下载包、校验和及配置 schema 并上传草稿；否则直接创建镜像发布草稿，省去重复构建。没有反向提交版本文件的步骤。
6. 生成并上传 release.json，写入本次发布说明，以完整版本号为标题，按 prerelease 配置正式／预发布。

正式发布默认使用 prerelease: false，并设为 GitHub 最新版本；测试发布明确设为 true，且不成为最新正式版。
上游 tag 中的 beta/rc 只表示来源，不决定自己的发布级别。更新检查按 GitHub 的 prerelease 字段筛选；
“包含预发布版本”开启时才纳入测试发布。旧版程序的识别修正随下一次程序发版生效。
发布级别调整不替换已有镜像或 tag；生产仍固定镜像摘要。

中途失败不会把不完整版本公开为正式 Release。检查工作流记录后，可重试失败任务：
重跑二进制发布前先核对现有草稿资产；已经公开的版本禁止重跑覆盖，使用新 fork.N 编号。
镜像构建中途可能已有某架构 tag，发布成功与否以完整 Release 清单为准。

## 多台生产机部署

在实际使用的维护项目中配置真实主机清单、专用 SSH 密钥和已核对的主机指纹。
不在应用仓库提交主机凭据、数据库密码或 API Key。

选择已核验的产物，先更新一台并验收，通过后用同一份清单及镜像摘要逐台更新。
使用私有 ops 自动流程时，canary 成功后才以同一成功任务编号运行 production，
并校验版本、摘要、ops 代码与主机清单一致。手动流程分别保存各台验收收据。
同一台没有版本变化时只验证，不重复进入维护和备份。

每台在旧版在线时拉取固定摘要镜像、核对迁移和回退兼容性，并临时保存配置。需要保留在途 WS 时使用[同机双实例交接](#同机双实例交接)。普通单实例仅修改 `AXONHUB_IMAGE` 后重建，关停时立即取消 WS，未结束的请求可能中断。Axon 维护更新不创建数据库
备份，包括全库及部分表导出；不更新数据库镜像，不重建数据卷。部署验收通过后
删除本轮临时配置副本，只保留非敏感版本、摘要和验收收据。历史副本清理另行授权。

迁移与验证失败时停止后续机器，保留现场；不自动恢复数据库，也不把更换旧镜像
视为完整回退。业务请求、真实计费和网络可达性按实际验收范围记录；本流程未建立
数据库恢复点。具体目录、执行状态与回退限制以实际维护仓库及服务器资料为准。
私有 ops 自动流程如仍强制导出数据库，不用于本轮维护，也不能把本文当作其已修改的证据。

### 同机双实例交接

[交接配置](../../../docker-compose.handoff.yml)让新实例接收新连接，旧实例处理完已接纳的轮次再退出。蓝槽是 `axonhub`，绿槽是 `axonhub-green`。已有 WS 不能迁移，原连接仍可发送 `response.interrupt`，切流后的管理页面不能中断另一进程的请求。两槽各占一份资源，不共享进程内限流、临时文件和会话缓存。

**先判断能否同时运行**

- 使用已初始化的 PostgreSQL、Docker Compose 2.24.4 或更高版本和可平滑重载的反代。核对新旧代码与现有数据兼容，无待执行的 schema 或 data migration。两槽都禁用自动迁移。
- **OAuth 渠道仅在确认整个并存期不会刷新凭据时交接**，包括后台提前刷新、请求触发的刷新和回退耗时。两进程可能同时向提供商刷新，定时任务归属文件不能防止这种情况。不确定时用单实例维护。
- 首次建库、迁移或需要独占维护时，先停止新流量，等旧连接业务结束，确认蓝绿两个进程都已退出，再用基础配置单独启动 `axonhub`。即使当前反代指向绿槽，也不能让蓝槽在线迁移。验证通过后把反代指向蓝槽，再恢复流量。下次交接先把 `owner` 对齐实际运行槽。
- 核对反代长连接超时。Nginx 的 [worker_shutdown_timeout](https://nginx.org/en/docs/ngx_core_module.html#worker_shutdown_timeout) 如有设置，须从重载起覆盖公网验收和旧槽关停全过程。旧实例启动时未设置 `AXONHUB_HANDOFF_SLOT` 或不支持排空时，旧连接仍会接纳新轮次，必须安排客户端停止提交并等旧连接业务结束。仅修改文件不能给已运行的实例启用排空。

`axonhub config preview` 中的 `handoff_slot` 只反映当前进程的 `AXONHUB_HANDOFF_SLOT` 环境变量。必须按容器分别设置，写到共用的 `config.yml` 不生效。

**蓝切绿示例**

1. 从预拉取前到写完验收记录，持有 Compose 目录的排他锁。在该目录同一 shell 执行 `exec 9<. && flock -n 9`，失败即停止。部署与清理共用此锁。准备 `handoff/`（目录权限 0755）和容器用户 `65532:65532` 独占读写的 `payload-blue/`、`payload-green/`（0700）。初次接入时按第 6 步的原子写法将 `blue` 写入 `handoff/owner`。再次交接前核对文件、运行槽和反代目标一致。
2. 将 `AXONHUB_IMAGE` 设为新摘要。在该 shell 定义 `dc() { docker compose -f docker-compose.yml -f docker-compose.handoff.yml "$@"; }`。额外的站点覆盖文件须显式加入并同时配置两槽，绿槽只继承基础文件。用 `dc config` 在本机核对两槽的数据库、环境、挂载、网络、资源限制和镜像，不记录敏感输出。PID 文件禁用或使用实例独立路径。确认反代能访问两个不同的回环端口，默认蓝 8090、绿 18090（`AXONHUB_GREEN_PORT`）。容器内须监听 8090，IP 访问控制须允许本机 `127.0.0.1` 探测。
3. 只启动空闲槽：`dc up -d --no-deps --wait --wait-timeout 90 axonhub-green`，不能对整个项目执行 `up`。核对新端口的 `/health` 版本、提交及 `/admin/system/status` 的 `isInitialized: true`。槽名错误或 `/run/axonhub-handoff/owner` 不可读、内容非 `blue` 或 `green` 会阻止启动。失败时检查新槽日志和目录权限，并按下方失败步骤收尾。
4. 只切换应用端口，保留 WS 升级头。执行 `nginx -t && nginx -s reload`，通过公网新连接验证版本、WS 握手和业务转发。失败时按下方失败步骤收尾，不执行第 5、6 步。
5. 验收通过后执行 `dc stop axonhub`。已启用交接的旧槽拒绝新生成，等待排队及在途轮次，完成后以 1001 关闭 WS。应用总关停期限两分钟，最多预留五秒用于强制取消和结算。检查 `dc ps -a`、退出码和日志。异常退出或 `AxonHub shutdown failed` 时记录受影响请求，不能标记为无损切换。
6. 确认旧进程已退出后，即使排空超时也要切换共享任务归属。执行 `echo green > handoff/owner.next && chmod 0644 handoff/owner.next && mv -f handoff/owner.next handoff/owner`。用 `dc exec -T axonhub-green cat /run/axonhub-handoff/owner` 确认输出为 `green`，核对下一周期共享任务执行情况。运行中文件失效只暂停共享任务。操作中断时先确认旧进程已退出，再补做本步，错过的调度不补跑。
7. 确认已退出槽的专属缓存目录没有其他使用者，清空其中 `v1/debug/` 和 `v1/sessions/` 的短期副本，避免停机后无人清理。回退或启动失败留下的停用槽也一样。不要清理活动槽或共享存储。记录当前容器、端口、镜像摘要、前一摘要及验收结果，更新维护清单，再执行 `exec 9<&-` 释放锁。下次反向交接时互换服务名和槽名。

**停旧槽前失败**：启动、就绪、版本、代理检查或公网验收任一步失败，都要保留旧目标。改过反代时先恢复配置并平滑重载，验证新连接已回到旧槽。即使新槽未接公网流量，也不能让它在后台继续刷新凭据。用 `dc ps -a` 确认本次创建或启动的候选槽，执行 `dc stop axonhub-green`（已接纳的轮次按第 5 步排空），确认它已退出且 `owner` 仍为 `blue`。按第 7 步只清理停用槽缓存，记录失败与回退结果，保留旧版验收清单并释放锁。旧槽已停止时不能照此回退，应先按第 6 步恢复当前服务的任务归属。

异常退出可能留下 `processing` 记录。新槽提升时不会按年龄取消另一进程的请求。确认没有活动请求后，在独占维护窗口重启唯一的活动槽，启动清理只处理超过一小时且没有预算占用的记录。未结算的预算另按恢复任务核查。

### 验收后回收本机旧镜像

生产部署与镜像清理共用 Compose 目录本身的排他 `flock`。从预拉取前持锁到收据写完。每台完成本机和公网验收后，原子替换 `release.json`、`deployment.json` 与升级收据。`deployment.json` 中的 `image` 和 `previousImage` 必须分别指向当前和上一次验收通过的固定摘要。删除临时配置副本并将收据标记为 `configurationBackup: removed` 后再释放锁。

1. [主机上的路径监听器](../../../scripts/maintenance/compose/axonhub-disk-images.path)在 `deployment.json` 变化后启动清理，等待部署释放目录锁。每日定时器补查遗留镜像。GitHub 发布成功本身不触发生产清理。
2. [清理程序](../../../scripts/maintenance/compose_disk.py)核对清单、收据、Compose、运行容器、回退镜像和内外健康。只按摘要删除本仓库早于当前构建、未被任何容器引用且无其他标签或共享引用的正式旧镜像。保留一个回退版。快照、其他仓库、数据卷和远端产物不参与。清单或引用变化时中止。
3. 进入部署目录，运行 `python3 /usr/local/lib/axonhub-disk/compose_disk.py images --config /etc/axonhub-disk/config.json` 可只读预览。释放部署锁后检查 `systemctl status axonhub-disk@images.service`，核对 `/var/lib/axonhub-disk/` 下与本次升级收据同名、另加 `.images.json` 的补充收据。确认 `completed`、当前与回退摘要、已删除清单及清理前后可用字节，再推进下一台。空间差值包含同期写入，不是镜像标称大小。
4. 失败时保留现场，按 `images.json` 和 `journalctl -u axonhub-disk@images.service` 检查实际进度。排除故障后重新预览，再启动该服务。不要全局清理未使用镜像，回退版通常没有容器引用。

`/etc/axonhub-disk/site` 指向受保护的 Compose 目录。主机配置、站点日志路径与凭据不入库。容量任务每 15 分钟更新 `capacity.json`，使用率达 70% 警告、85% 严重，两级都会写分级 journal 并使本次服务失败。每天的 `daily.json` 保留最近 90 个采样日的数据库、主要表、WAL 和文件系统用量。站点日志按天轮转，每小时另查 100 MiB 上限，压缩保留 14 份。数据库保留策略见[存储维护](../guides/storage-maintenance.md)。

## 按需快照镜像

快照使用与正式发布相同的版本格式和来源约束：基线 tag 必须同时包含原始上游与继承 fork；源码历史已包含更晚的 fork.N 时，不能继续以旧编号生成快照。历史 ChouUn 配置的 .syh.N 快照校验仍保留。

发布编号下限仅约束所选基线；检查已合入的历史 tag 时允许更早编号，仍拒绝源码已包含更晚版本却选择旧基线。

少量改动需要提前部署时，在维护分支的 Actions 中手动运行“按需构建快照镜像”
（`.github/workflows/snapshot.yml`）。输入完整 40 位源码提交号 `commit` 和已公开的
正式基线 `base_version`，例如已发布的历史版本 `v1.0.0-beta10-fork.7.syh.19`（beta12 发布后再选对应正式版本）。
不创建 Git tag、Release 或新的发布编号，也不自动部署生产机。
手动入口要求工作流存在于 GitHub 默认分支；本仓库默认分支为 `release/v1.0.x`。

工作流核对来源仓库、维护分支、两层上游和基线祖先关系；源码已包含更晚编号时拒绝
沿用旧基线。普通快照拒绝基线以来 `internal/ent/schema/` 或
`internal/ent/migrate/` 的变化；这不代替对业务持久写入、配置及回退兼容性的人工审阅。
涉及迁移或不兼容数据变化时另定升级方案，不套用本入口。

测试和双架构构建均固定到输入提交；临时 PostgreSQL 启动、版本及提交标签检查通过后，
保存 `snapshot.json` 为 Actions 附件。程序版本为
`<正式基线>+snapshot.<12 位提交号>.<运行编号>.<重跑次数>`；镜像标签为
`snapshot-<12 位提交号>-<运行编号>-<重跑次数>`，重跑产生独立身份。
构建标识不改变正式版本排序，下一正式版本仍可正常识别。镜像标签和程序版本分别传入，
不覆盖正式版本镜像；部署始终固定摘要。构建中途失败可能留下镜像，但没有成功清单时
不得据此认定可部署。失败后选择重跑整个工作流，重新准备独立身份；
仅重跑失败任务会因沿用旧快照身份被拒绝，避免覆盖原产物。

`snapshot.json` 包含 `kind: snapshot`、`snapshotId`、正式基线及提交、源码提交、
程序版本、两层上游、固定镜像摘要、三个镜像标签、架构及运行地址。部署前核对构建成功
与清单一致，将清单保存至维护资料，不能只依赖可能到期的 Actions 附件。
各台分别记录实际镜像和验收结果；沿用上一节的在线准备、短时应用重建、不备份数据库
及失败停止推进的规则。健康检查不代表真实供应商请求或计费已验证。

### 手动退役与回收

快照是版本间临时产物，不作为长期归档。由用户需要时发起手动清理，
不添加定时检测、正式发版后的自动检测或删除钩子。
正式 Release 发布成功不等于所有服务器已切换：清理时核对实际运行与回退引用，
只退役已被正式版或新快照替代、各目标部署验收通过且无剩余引用的旧快照。

列出服务器本地镜像、GHCR 多架构镜像及 amd64/arm64 子镜像、Actions 附件的实际目标，
按现有删除授权回收。删除前检查所有容器引用和共享摘要，不按前缀或时间一刀切，
不删除关联的正式镜像。仍使用、需要回退或用途未明的快照保留并注明原因。
保留不含凭据的提交、摘要、构建地址、部署及回收收据；未清理项如实记录。

正式版或新快照替换旧快照时，可手动运行 `retire-snapshot.yml`，输入 `old_run` 和已经完成所有
目标部署验收的 `replacement_run`。正式版须为成功的 release 工作流及已公开的非预发布版本，接受当前 `-fork.N` 和历史 `.syh.N`，
并校验 `release.json` 的版本、提交、双架构和构建地址。默认只列出精确计划；确认授权和运行／回退引用后，
以 `execute=true` 执行。此入口不连接服务器，服务器核对和本地镜像删除仍由维护流程完成。
它沿用发布时的仓库 `GITHUB_TOKEN` 管理本仓库关联的 GHCR 包，不要求扩大个人令牌范围。
只删除旧清单的三个精确镜像标签对应的包版本，以及旧任务的清单和 `.dockerbuild`
附件；共享其他标签或与替代镜像同摘要时拒绝删除。保留原工作流历史和退役收据，
部分失败时记录已完成项并停止，不自动重试或扩大删除范围。
