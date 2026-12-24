# AxonHub Plugin

插件开发工具和示例的统一入口。开发指南见 [中文文档](../docs/zh/development/plugins.md)和 [English documentation](../docs/en/development/plugins.md)。

## 目录

- [`registry.json`](registry.json) 随上游同步。「上游」来源在线读取 `looplj/axonhub` 的 `unstable` 分支。
- [`market/`](https://github.com/Syh1906/axon-hub-plugins) 是可选子模块。「Syh1906」来源在线读取独立仓库 `main` 分支的 `registry.json`。
- [`../cmd/pack-plugin`](../cmd/pack-plugin)：独立 Go 模块的打包器。`go install github.com/looplj/axonhub/cmd/pack-plugin@unstable` 安装 `unstable` 分支上的当前提交。
- [`examples/notes/`](examples/notes/README.md)：可安装的 Notes UI 插件示例。
- [`examples/event-log/`](examples/event-log/README.md)：可安装的事件记录示例，用来确认事件已经送达。
- [`examples/failover-guard/`](examples/failover-guard/README.md)：可安装的故障转移事件插件示例。
- [`examples/star-history/`](examples/star-history/README.md)：可安装的 Star 历史示例，用来演示宿主代发的出站请求。
- [`examples/temperature-cap/`](examples/temperature-cap/README.md)：可安装的请求钩子示例，按配置写入 `temperature`。

## 联调独立仓库的插件

日常开发和部署 AxonHub 可以跳过这一步。需要联调插件时，在主仓库根目录拉取当前提交指定的版本。

```bash
git submodule update --init -- plugins/market
git submodule status -- plugins/market
```

在子模块里开发前，先用 `git -C plugins/market status` 核对当前分支和未提交的更改。首次拉取通常停在指定提交上，请先切到开发分支再改代码。按[贡献指南](https://github.com/Syh1906/axon-hub-plugins/blob/main/CONTRIBUTING.md)在独立仓库提交和发布插件。只有需要更新联调基线时，才在主仓库提交新的子模块指针。

拉取源码不会安装或启用插件。在「插件市场」核对卡片左下角的来源后，可以安装已上架的版本。试用本地修改时，请在「插件」页面上传打好的 `.axplugin` 包。

## 打包示例

在仓库根目录执行：

```bash
go run -C cmd/pack-plugin . ../../plugins/examples/notes
go run -C cmd/pack-plugin . ../../plugins/examples/event-log
go run -C cmd/pack-plugin . ../../plugins/examples/failover-guard
go run -C cmd/pack-plugin . ../../plugins/examples/star-history
go run -C cmd/pack-plugin . ../../plugins/examples/temperature-cap
go run -C cmd/pack-plugin . ../../plugins/examples/notes -o /tmp/notes.axplugin
```

默认生成插件目录旁边的 `<目录名>.axplugin`，已被 Git 忽略。输出必须在插件目录外面。包内包含 `manifest.json`、`ui/` 下的文件、根目录 `plugin.js`，以及从 `plugin.js` 静态相对 import 到的文件。其他文件（例如 README、`.git`、`.claude`、`node_modules`、测试文件）不会进入包，命令会列出被跳过的路径。安装步骤见 [Notes 示例](examples/notes/README.md#安装)、[Event Log 示例](examples/event-log/README.md#安装和验收)、[Failover Guard 示例](examples/failover-guard/README.md#安装) 和 [Star 历史示例](examples/star-history/README.md#安装)。

打包器是独立模块，复制了服务端的 moejs 解析和模块链接来收集静态依赖，不执行插件代码，也不转换或合并源码。动态 `import()` 不会额外收集文件。服务端仍在安装时校验 manifest 兼容性和插件导出。
