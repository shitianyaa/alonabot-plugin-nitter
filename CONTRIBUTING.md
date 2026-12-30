# 参与开发

代码分层、核心链路与不变量见[架构说明](docs/architecture.md)。

## 环境准备与常用命令

需要 Go（版本见 `go.mod`）。Shell 脚本使用 `sh`（LF 行尾），Windows 可在 Git Bash 中运行，分层检查也提供 PowerShell 脚本。

```sh
sh scripts/setup.sh
```

它会下载 Go 模块依赖，并将与 `go.mod` 同版本的 `alonabot` CLI 构建到 `.tools/`。

| 命令 | 用途 |
| --- | --- |
| `sh scripts/check.sh` | 提交前全量检查（`gofmt`、依赖分层、`go vet`、`go mod`、单测与 `alonabot check`） |
| `sh scripts/check.sh --fast` | 快速静态检查（格式、依赖分层与 `go vet`） |
| `sh scripts/layers.sh` / `pwsh -File scripts/layers.ps1` | 检查内部包单向依赖规则 |
| `sh scripts/test.sh -race -count=1` | 运行全部测试及并发竞态检测（需 CGO 与 C 编译器） |
| `sh scripts/alonabot.sh check .` | 校验 `plugin.yaml`、`plugin_config_schema.json` 与多语言文案 |
| `sh scripts/alonabot.sh test .` | 离线加载插件，核对已注册的指令、正则路由与定时任务 |

### 测试说明

- 常规单元测试全部使用本地 mock 数据，不访问真实外网。
- `plugin_test.go` 中的端到端用例基于内嵌 Core（`plugintest`），在 Linux/macOS 默认运行（Windows 因上游 v0.8.0 `reply_store.go` 驱动器路径 URI 问题自动跳过，CI 会在 Ubuntu 上完整运行）。
- 如需对接自建 Nitter/Shitter 镜像站做真实联调，可准备本地 `.env` 文件（切勿提交），运行：

```sh
NITTER_TEST_ENV_FILE=/path/to/.env go test -tags=live -v -run TestLiveMirrorAndPublicResolvers .
```

## 修改与提交

1. 从最新的 `main` 新建分支（如 `feat/主题`、`fix/主题`、`refactor/主题`），单个 PR 聚焦一件事。
2. 按[架构说明](docs/architecture.md)归位代码；新增内部包时同步更新 `scripts/layers.txt`。
3. 指令、配置或行为变化同步更新 `README.md` 与 [docs/usage.md](docs/usage.md)；用户可感知的变更记录到 `CHANGELOG.md` 对应版本章节。
4. 提交前运行 `sh scripts/check.sh`（以及条件允许时的 `sh scripts/test.sh -race -count=1`）。

提交与 PR 标题建议使用 `type(scope): 摘要`（如 `feat(source): 补充新镜像解析`、`fix(delivery): 修复相册分组上限`）。

## 工作流与发布

自动检查只由 Go 功能源码、Go 模块文件、插件清单、配置 Schema 或 i18n 资源变更触发。仅修改文档、工作流、脚本或测试时，推送和 PR 都不会启动工作流。手动触发不受此限制。

- **CI（`.github/workflows/ci.yml`）**：PR 直接触发，推送到 `main` 或手动打包时由 Release 调用。检查包括格式检查、分层检查、`go vet`、`go mod tidy -diff`、`-race` 测试与 `alonabot check .`；存在 `CHANGELOG.md` 时同步校验 `plugin.yaml` 版本号与对应 `## v<version>` 章节。
- **Release（`.github/workflows/release.yml`）**：
  打包任务依赖同一提交的 CI 检查，检查失败或取消时不会打包或发布。

  1. 升级 `plugin.yaml` 的 `version` 并补充 `CHANGELOG.md` 同名章节，合入 `main` 后自动构建五平台安装包、在 Linux Core 中实装激活验证并发布正式 Release（同版本已发布时自动跳过）。
  2. 也可在 GitHub Actions 手动触发 `Release` 工作流，选择 `artifact`（仅上传产物，支持单平台或五平台）、`prerelease`（预发布）或 `release`（正式发布）。
