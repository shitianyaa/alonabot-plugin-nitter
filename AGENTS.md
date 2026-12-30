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

## 协作范围

- 问答、排查和审查先给出结论、依据与建议。收到修改要求后再改文件，沿用当前任务分支和已有改动。
- 默认只改本地。提交、推送、开 PR、手动触发工作流、合并和发布分别按明确授权执行。已有授权不重复确认。明确要求提 PR 时，包含必要的建分支、验证、提交和推送。
- 本地构建只生成指定平台的包。未经授权不安装依赖、不操作生产环境或真实群聊。联调只访问已指定的测试来源。
- 本地进度记录沿用同一任务的原记录。不要提交个人记录、`.agents/`、`.env`、实例地址、令牌或构建产物。

## 实现约定

1. 严格遵守 `scripts/layers.txt` 的 L0→L4 单向依赖：入口包（`command`、`preview`）不直接引用 `delivery`、`media`、`source`、`store`。
2. 订阅分组配置以 AlonaBot 插件配置为唯一真源，不在 SQLite 建配置镜像表；通过 `config.SaveGroups` 写回。
3. 投递按 `send.MessageFormats` 能力决策，不硬编码 Adapter 名称；发送终态未知时禁止自动重发。
4. 自建实例地址（含密钥路径）与代理地址必须经 `network.Sanitizer` 脱敏后再写日志或反馈给用户。
5. 全链路日志使用 `slog.*Context(ctx, ...)`，确保绑定 AlonaBot WebUI Trace。
6. 每次查询/推送下载的临时媒体文件必须在投递结束后立即删除。
7. 重试、限速、超时和翻页优先使用内部默认值。只有需要用户独立控制的行为才增加面板选项。
8. 日志列表直接显示分组或来源、操作和结果。排期标明北京时间，异常说明原因和回退结果。详细计数、回执和耗时保留结构化字段。

## 验证与交付

- 功能改动提交前运行 `sh scripts/check.sh`。涉及并发或状态机时补跑 `sh scripts/test.sh -race -count=1`。缺少 CGO 或 C 编译器时如实说明。Windows 跳过的嵌入式 Core 用例可在已有 Linux 环境补跑。
- 按公开行为补测试，先合并到已有场景。下层覆盖边界，上层验证接线。优先用本地 HTTP 服务、SQLite 和嵌入式 Core。只改文档时校对内容和链接，只改工作流时核对触发条件和任务依赖。
- 外部联调与离线门禁分开。按[联调说明](CONTRIBUTING.md#测试说明)复用本地 `.env`，按任务选择博主、List、媒体下载清理和指定单帖。核对实际解析源，区分首选成功、回退成功和接口不可用。
- 推送前检查暂存内容和目标分支。仅修改文档、工作流、脚本或测试时，不触发远端门禁。自动打包先通过同一提交的 CI，再比较推送前后的 `CHANGELOG.md` 顶部版本。版本递增且与 `plugin.yaml` 一致才进入自动打包。不要为测试打包擅自改版本。
- 本地打包命令见[参与开发](CONTRIBUTING.md#本地打包)。交付时说明分支、提交、产物路径、已完成的验证与限制。详细日志留在本地。
