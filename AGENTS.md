# 推文订阅插件开发入口

面向 AlonaBot `0.8.0+` 的公开 X/Twitter 推文查询、推文链接自动解析与博主/List 定时订阅插件。使用者说明见 [README](README.md) 与 [指令与配置](docs/usage.md)。

## 按任务查阅

| 任务 | 先读 | 主要修改位置 |
| --- | --- | --- |
| 了解分层与数据流 | [架构说明](docs/architecture.md) | `scripts/layers.txt` |
| 调整抓取源或镜像解析 | [架构说明](docs/architecture.md) | `internal/source/`、`internal/network/` |
| 调整配置项或热写回 | [指令与配置](docs/usage.md) | `plugin_config_schema.json`、`i18n/`、`internal/config/` |
| 调整指令或链接解析入口 | [指令与配置](docs/usage.md) | `internal/command/`、`internal/preview/`、`internal/query/` |
| 调整订阅流水线或 SQLite 状态 | [架构说明](docs/architecture.md#定时订阅四阶段流水线) | `internal/subscription/`、`internal/store/` |
| 调整媒体、翻译、排版或三平台投递 | [架构说明](docs/architecture.md) | `internal/media/`、`internal/translate/`、`internal/render/`、`internal/delivery/` |
| 环境准备、检查与发布 | [参与开发](CONTRIBUTING.md) | `scripts/`、`.github/workflows/` |

## 规则

1. 严格遵守 `scripts/layers.txt` 的 L0→L4 单向依赖：入口包（`command`、`preview`）不直接引用 `delivery`、`media`、`source`、`store`。
2. 订阅分组配置以 AlonaBot 插件配置为唯一真源，不在 SQLite 建配置镜像表；通过 `config.SaveGroups` 写回。
3. 投递按 `send.MessageFormats` 能力决策，不硬编码 Adapter 名称；发送终态未知时禁止自动重发。
4. 自建实例地址（含密钥路径）与代理地址必须经 `network.Sanitizer` 脱敏后再写日志或反馈给用户。
5. 全链路日志使用 `slog.*Context(ctx, ...)`，确保绑定 AlonaBot WebUI Trace。
6. 每次查询/推送下载的临时媒体文件必须在投递结束后立即删除。

## 验证

改完后运行 `sh scripts/check.sh`（覆盖格式、依赖分层、`go vet`、`go mod`、单测与 `alonabot check .`）；涉及并发或状态机时补充运行 `sh scripts/test.sh -race -count=1`。只改文档时核对内部链接与配置字段名即可。

提交、推送、开 PR 和发布需要仓库所有者明确同意。
