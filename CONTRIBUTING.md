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

- 常规测试在本地运行，优先使用本地 HTTP 服务、SQLite 和嵌入式 Core，不依赖公网接口或私人镜像。
- `plugin_test.go` 中的端到端用例基于内嵌 Core（`plugintest`），在 Linux/macOS 默认运行（Windows 因上游 v0.8.0 `reply_store.go` 驱动器路径 URI 问题自动跳过，CI 会在 Ubuntu 上完整运行）。
- 如需对接自建 Nitter/Shitter 镜像站做真实联调，可准备本地 `.env` 文件（切勿提交），运行：

```sh
NITTER_TEST_ENV_FILE=.env go test -tags=live -count=1 -v -run TestLiveMirrorAndPublicResolvers .
```

联调使用本地文件的 `NITTER_PROBE_INSTANCE` 和可选的 `NITTER_PROBE_LIST_ID`。可通过 `NITTER_PROBE_USER` 和 `NITTER_PROBE_STATUS_URL` 指定博主和单帖，省略单帖时取首条样本。日志分别记录首选和实际解析源。普通检查不访问这些外部服务。

## 修改与提交

1. 延续已有任务分支。新任务通常从最新的 `main` 建分支，同一个 PR 聚焦一个目标。
2. 按[架构说明](docs/architecture.md)归位代码，新增内部包时同步更新 `scripts/layers.txt`。
3. 指令、配置或行为变化同步更新相关使用文档。确定发布版本后再更新 `CHANGELOG.md` 和 `plugin.yaml`，不添加未发布占位章节。
4. 功能改动提交前运行 `sh scripts/check.sh`。并发或状态机变更在支持 CGO 的环境补跑 `sh scripts/test.sh -race -count=1`。仅改文档时核对内容和链接即可。

提交与 PR 标题建议使用 `type(scope): 摘要`（如 `feat(source): 补充新镜像解析`、`fix(delivery): 修复相册分组上限`）。

## 本地打包

在仓库根目录从已验证的干净提交构建。以 Linux amd64 为例，选择新的输出目录，保留已有测试包。

```sh
out="build/$(git rev-parse --short HEAD)"
mkdir -p build && mkdir "$out" &&
  sh scripts/alonabot.sh pack . --target linux/amd64 --out "$out" &&
  (cd "$out" && sha256sum *.tar.gz > SHA256SUMS.txt && sha256sum -c SHA256SUMS.txt)
```

核对包内 `plugin.yaml` 的版本、入口和目标平台，确认 `component` 具有可执行权限，并用 `go version -m` 检查实际编译平台。本地打包不需要修改版本或触发 GitHub Actions。

## 工作流与发布

自动检查只由 Go 功能源码、Go 模块文件、插件清单、配置 Schema 或 i18n 资源变更触发。仅修改文档、工作流、脚本或测试时，推送和 PR 都不会启动工作流。手动触发不受此限制。

- **CI（`.github/workflows/ci.yml`）**：PR 直接触发，推送到 `main` 或手动打包时由 Release 调用。检查包括格式检查、分层检查、`go vet`、`go mod tidy -diff`、`-race` 测试与 `alonabot check .`；同步校验 `plugin.yaml` 版本号与对应 `## v<version>` 章节。
- **Release（`.github/workflows/release.yml`）**：
  打包任务依赖同一提交的 CI 检查，检查失败或取消时不会打包或发布。

  1. 功能代码合入 main 且 CI 通过后，比较整次推送前后的 CHANGELOG.md 顶部版本。仅版本递增且与 plugin.yaml 一致时自动构建五平台安装包，在 Linux Core 中实装激活验证并发布正式 Release。已有同名标签或发行版时停止。
  2. 也可在 GitHub Actions 手动触发 `Release` 工作流，选择 `artifact`（仅上传产物，支持单平台或五平台）、`prerelease`（预发布）或 `release`（正式发布）。
