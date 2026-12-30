# 架构说明

## 分工

| 位置 | 层级 | 负责什么 |
| --- | --- | --- |
| `cmd/alonabot-plugin-nitter/` | 入口 | `sdk.Run(plugin.New())` 进程启动 |
| `plugin.go` | 装配 | 嵌入清单/Schema/i18n，管理原子运行态（`runtimeHolder`）、SQLite 迁移、通过 `OnConfigLoad` 补齐分组 ID、热重载与生命周期 |
| `internal/command/` | L4 | 10 条聊天指令注册、参数解析与管理员权限声明（薄入口） |
| `internal/preview/` | L4 | 基于 Core 原生 `p.Regex` 的推文链接自动解析路由（薄入口） |
| `internal/query/` | L3 | 手动 `/推文`、`/推图` 与链接自动解析编排、冷却限流与 60 秒防抖 |
| `internal/logtext/` | L0 | 列表摘要中的分组名、投递状态与安全错误分类 |
| `internal/runenv/` | L2 | 在请求开始时绑定同一代配置、抓取器、下载器和脱敏器，热更新不改变在途请求 |
| `internal/subscription/` | L3 | 四阶段订阅推送流水线、动态 Cron/间隔任务同步、暂停/恢复/清理/黑名单/博主导入导出 |
| `internal/source/` | L2 | 多源抓取路由器；`fxtwitter/`、`vxtwitter/`、`nitter/`（RSS/HTML/List/Shitter 解码）彼此独立 |
| `internal/media/` | L2 | 媒体筛选、画质/码率排序、xdown 视频补源与单次临时文件流式下载（MIME 嗅探与体积上限） |
| `internal/translate/` | L2 | 复用 `sdk/ai/llm` 的单条/分批翻译与二分拆批降级 |
| `internal/render/` | L2 | 纯文本、Markdown、纯链接降级与帮助卡片 HTML 排版（不碰网络与 SDK） |
| `internal/delivery/` | L2 | 按会话能力适配 OneBot 11 / Telegram / QQ 官方投递、媒体单次预上传与终态分类 |
| `internal/config/` | L1 | 强类型配置读取、默认值与合法性校验、会话 Profile 叠加、分组 ID 分配与 `UpdateConfig` 写回 |
| `internal/store/` | L1 | 受管 SQLite 迁移（`sqlitedb.Migrations`）与运行态持久化（已读去重、水位、逐目标投递状态、黑名单、暂停态） |
| `internal/model/` | L0 | 领域模型、用户名/List ID 规范化、推文/主页链接提取与错误/状态枚举（零 SDK 依赖） |
| `internal/network/` | L0 | 作用域分流 HTTP 客户端（`all`/`api`/`nitter`）、URL 安全校验、响应限长与日志脱敏 |

## 单向依赖

内部包严格遵守自上而下的单向依赖：

```text
command、preview (L4)
  ├─→ query (L3) ─────────→ config (L1)、delivery / media / render / source / translate (L2)
  └─→ subscription (L3) ──→ config / store (L1)、delivery / media / render / source / translate (L2)
                               └─→ model / network (L0)
```

- L4 入口包之间互不引用，也不直接引用 `delivery`、`media`、`source` 或 `store`。
- L2 功能包彼此解耦，全部只向下依赖 L0（`delivery` 额外依赖 `render`）。
- 依赖方向由 [scripts/layers.txt](../scripts/layers.txt) 声明，通过 `sh scripts/layers.sh`（或 `pwsh -File scripts/layers.ps1`）在本地与 CI 强制校验。

## 核心链路

### 手动查询与推文链接自动解析

1. `command` 解析 `/推文`、`/推图` 参数，或 `preview` 通过 Core 侧 `p.Regex` 捕获聊天中的状态链接。
2. 入口叠加会话 Profile 配置后交由 `query.Service` 处理，通过 `query.ReplyTarget` 传递回复能力。
3. 若输入为单条状态链接，调用 `source.Router.ResolveStatus`（FxTwitter → VxTwitter）；若为博主用户名或主页链接，校验普通用户 15 秒冷却（管理员跳过）后调用 `source.Router.FetchBlogger`。
4. 过滤敏感推文后按需调用 `translate.Enrich` 翻译、通过 `media.Downloader` 下载临时文件并用 `render.FormatTweet` 排版。
5. `delivery.Service.Deliver` 按会话能力发送，结束后 `defer` 立即清理本次临时媒体文件；链接自动解析仅在发送确认成功后登记 60 秒会话防抖。

### 定时订阅四阶段流水线

1. **同步与触发**：插件激活与配置热重载后，`subscription.Service.SyncTasks` 按每个启用分组的间隔分钟与 `Asia/Shanghai` 每日时刻同步 Core 定时任务（`task.nitter_group_check`）。
2. **阶段一 · 扫描**：博主分组按后端选择 Fx JSON 时间线或自建实例。使用自建实例、过滤转推且有多个博主时，按 250 字符预算合并拉取 Nitter RSS，未命中的账号单账号补查；List 分组固定走自建实例的 `/i/lists/<id>/rss` 并按需回退 HTML。
3. **阶段二 · 基线与去重**：首次运行的分组、清理后或暂停恢复后的分组仅建立基线并写入水位，不补发历史推文；常规轮次过滤黑名单、已送达记录与重复状态 ID，按全组推文 ID 从新到旧选取限额内的推文。
4. **阶段三 · 媒体预上传与翻译**：按分组开关执行分批翻译；单条推文的媒体只下载一次，并通过 `delivery.UploadFiles` 向 Core 上传一次生成 `MediaRef`，供本组全部推送目标复用，随后清理临时文件。
5. **阶段四 · 逐目标投递与落盘**：媒体上传完成后按实际直发单条或合并分块写入 `sending` 状态，按目标记录完整接受、部分接受、拒绝或失败等终态，未尝试的目标会阻止所有关联来源推进进度；发送状态未知（`unknown`）时绝不重发；插件下次启动时通过 `store.RecoverInterrupted` 将意外中断的 `sending` 转为安全终态。

## 必须保持的约定

- **配置唯一真源**：订阅分组只存于 AlonaBot 插件配置中，SQLite 不建分组配置镜像表；分组自动分配隐藏稳定 ID，改名后仍沿用原进度。
- **不补发历史积压**：新建分组首轮检查、`/推文清理` 后首轮以及 `/推文恢复` 后首轮一律只重建基线，防止刷屏。
- **未知终态禁重发**：媒体上传或消息发送出现超时/状态未知时停止自动重发，避免重复刷消息。
- **临时文件零残留**：每次查询或推送产生的临时媒体文件放在插件私有数据目录 `tmp/`，单次投递结束后立即删除，插件激活时自动清扫 `nitter-media-*` 残留。
- **敏感信息脱敏**：自建实例地址（含密钥路径）与代理地址（含凭据）经过 `network.Sanitizer` 脱敏后再写入日志或返回给用户。
