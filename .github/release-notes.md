# v1.0.0-rc1-fork.51

三种正则关联均支持按数字后缀排序。开启「版本较新优先」后，同一渠道的同一条规则先按 `version` 比较版本号，版本相同时再按 `versionSuffix` 比较数字后缀，较大的数字优先。

例如，以下规则会把 DeepSeek Flash 4.2 排在 4.1 前。同为 4.1 时，`1214` 排在 `0101` 前，跨年也按数字比较。

```regex
^deepseek-v(?<version>\d+\.\d+)-flash-(?<versionSuffix>\d{4})$
```

未使用 `versionSuffix` 的规则保持原有顺序。单条和批量关联的使用说明都提供了示例，预览会列出版本号或数字后缀无效的型号。

精简正式版提供 Linux amd64、arm64 镜像和固定摘要清单 `release.json`。从 fork.50 升级无需数据库迁移或新增必填配置。

从 fork.49 直接升级时，启动过程会补上 fork.50 的交易回执字段和唯一索引。请预留建索引的时间，回退前先核对未结算的交易。[升级与回退说明](https://github.com/Syh1906/axon-hub/releases/tag/v1.0.0-rc1-fork.50)
