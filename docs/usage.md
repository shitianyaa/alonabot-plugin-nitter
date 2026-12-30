# 指令与配置

## 指令

### 公开查询

| 示例 | 说明 |
| --- | --- |
| `/推文 nasa`、`/推文 nasa 3` | 查询公开博主最近推文，默认 5 条，最多 20 条 |
| `/推文 https://x.com/nasa 2` | 直接贴博主主页链接查询 |
| `/推文 https://x.com/nasa/status/123456` | 直接解析单条推文链接（不受被动链接解析开关限制） |
| `/推图 nasa 2` | 仅筛选带图片或视频的推文 |
| `/推图 nasa 2 图片`、`/推图 nasa 1 视频` | 按媒体类型筛选；`/推图 ... 视频` 可在全局关闭视频时仅对本次临时发送视频 |
| `/推图 https://x.com/nasa/status/123456 视频` | 直接提取单条推文的指定类型媒体 |
| `/推文帮助` | 优先通过 AlonaBot 渲染服务输出帮助图片，不可用时自动降级为纯文本 |

说明：
- 用户名参数会自动兼容 `@nasa`、纯用户名、X/Twitter 主页链接，以及末尾误带的中文标点。
- 普通用户在同一会话连续执行 `/推文` 或 `/推图` 有 15 秒内置冷却；AlonaBot 管理员免冷却。
- `/推图` 媒体类型关键词支持 `图片`/`图`/`image`/`img`/`photo` 与 `视频`/`动图`/`gif`/`video`。

### 管理员运维

以下指令均要求 AlonaBot 管理员权限（`permission.Admin`）：

| 示例 | 说明 |
| --- | --- |
| `/推文检查`、`/推文检查 科技组` | 立即检查当前会话对应的订阅分组并推送新帖。当前会话仅关联一个分组时可省略分组名；目标不包含当前会话的分组无法在当前会话触发 |
| `/推文暂停`、`/推文暂停 科技组` | 暂停指定分组或全部推文推送（状态持久化到 SQLite，重启后保留） |
| `/推文恢复`、`/推文恢复 科技组` | 解除暂停并标记下次检查重建基线，避免补发停机期间的历史积压 |
| `/推文清理`、`/推文清理 科技组` | 清空指定分组或全部分组的已读记录与扫描水位，下次检查重新建立基线 |
| `/推文黑名单 查看 [目标SID]` | 查看当前会话（或指定目标 SID）的跨分组作者黑名单 |
| `/推文黑名单 添加 user1,user2 [目标SID]` | 将一位或多位作者加入黑名单，支持逗号或空格分隔及主页链接 |
| `/推文黑名单 删除 user1 [目标SID]` | 从黑名单移除作者 |
| `/博主导入 nasa,spacex [分组名]` | 批量导入博主到博主分组并通过 `UpdateConfig` 热写回配置；仅有一个博主分组时可省略分组名 |
| `/博主导出`、`/博主导出 科技组` | 导出指定或全部博主分组的启停状态与用户名清单（逗号分隔，可直接再导入） |

`/推文黑名单` 子命令同时支持英文别名：`查看`（`list` / `show` / `查询`）、`添加`（`add` / `增加`）、`删除`（`remove` / `del` / `delete` / `移除`）。参数末尾包含 `:`（完整会话 SID）时操作该目标会话，否则默认操作当前会话。

## 推文链接自动解析

开启 `preview.enabled` 后，聊天消息中包含合法单条推文链接（`x.com`、`twitter.com`、`fxtwitter.com`、`vxtwitter.com`、`fixupx.com`、`fixvx.com` 的 `/status/<ID>` 或 `/statuses/<ID>`）时自动解析并发送正文与媒体。

- 链接自动解析会尝试附带图片与视频（受单视频 180 秒时长与 25 MiB 体积上限约束），不受全局「发送视频」关闭的影响。
- 解析源优先尝试 FxTwitter，失败时自动回退 VxTwitter，再回退自建实例。
- 仅在发送确认成功后登记 90 秒同会话防抖，避免短时间重复贴链刷屏。

## 配置

所有配置项均为热重载（`reload: hot`），在 WebUI 保存后自动重建 HTTP 客户端、抓取路由并同步定时任务，无需重启插件。

### 支持按会话覆盖的配置项（Profile）

下列字段可在 AlonaBot [Profile](https://alonabot.github.io/docs/advanced/profiles) 中按会话或账号覆盖：

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `query.default_limit` | `5` | 手动 `/推文`、`/推图` 未指定数量时的默认条数，范围 `1–20` |
| `query.filter_reposts` | `true` | 手动查询时是否过滤纯转推 |
| `query.filter_sensitive` | `true` | 手动查询与推文链接自动解析是否跳过敏感推文（引用敏感推文时同步隐藏引用正文） |
| `preview.enabled` | `false` | 是否开启推文链接自动解析 |
| `content.translate_enabled` | `false` | 是否对手动查询与推文链接自动解析启用 AI 翻译 |

### 抓取与代理（`fetch`）

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `fetch.backend` | `mix` | 博主抓取后端：`mix`（FxTwitter 优先、失败回退自建）、`nitter`（仅自建）、`fx`（仅 FxTwitter） |
| `fetch.instances` | `[]` | 自建 Nitter/Shitter 基础地址列表，每行一个，完整保留密钥路径前缀（如 `http://nitter:8080/my-key`） |
| `fetch.http_proxy_enabled` | `false` | 是否启用出站代理；关闭时完全直连，忽略已填写地址与环境变量 |
| `fetch.http_proxy_scope` | `all` | 开启代理时生效：`all`（全部请求与媒体）、`api`（仅 Fx/Vx/xdown 与外部媒体）、`nitter`（仅自建实例） |
| `fetch.http_proxy_url` | 开启时必填 | HTTP / HTTPS / SOCKS5 代理地址，例如 `http://127.0.0.1:7890` |

### 链接自动解析群聊范围（`preview`）

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `preview.group_mode` | `all` | 开启链接解析时生效：`all`（允许全部群聊）、`blacklist`（黑名单）、`whitelist`（白名单） |
| `preview.groups` | `[]` | 通过 `core.chats` 直接勾选现有群聊，与 `group_mode` 配合生效（私聊不受群聊黑白名单限制） |

### 媒体与翻译（`content`）

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `content.send_images` | `true` | 是否发送推文图片附件 |
| `content.send_videos` | `false` | 是否发送推文视频/GIF 附件（单视频超过 180 秒或 25 MiB 时自动跳过） |
| `content.translate_model` | `""` | 翻译所用 AI 模型（来源 `@agent/ai.models`），留空使用 Agent 默认模型 |

### 定时订阅分组（`push.tweet_groups`）

在 WebUI 中按「博主分组（`blogger`）」与「List 分组（`list`）」两类模板新增或维护，每个分组会自动分配并隐藏稳定 ID（`grp_<8位十六进制>`），改名不丢推送进度。新增或复制分组时，插件在保存配置时一并补齐缺失的 ID，并为重复项分配新 ID。

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `name` | 必填 | 分组显示名称，用于 `/推文检查`、`/博主导入` 等指令匹配 |
| `enabled` | `true` | 是否启用该分组的定时任务 |
| `watch_users` | `[]` | 仅 `blogger` 模板：订阅的公开博主用户名（无需 `@`，也兼容主页链接） |
| `watch_lists` | `[]` | 仅 `list` 模板：公开 Twitter List 的数字 ID（固定走自建 Nitter/Shitter） |
| `push_targets` | `[]` | 推送目标会话，通过 `core.chats` 直接勾选群聊、私聊或频道 |
| `check_interval_minutes` | `30` | 定时检查间隔（分钟，范围 `0–1440`）；设为 `0` 关闭间隔检查，仅保留每日固定时刻 |
| `daily_check_times` | `[]` | 每日固定检查时刻列表（`HH:MM`，按 `Asia/Shanghai` 计算，如 `08:00`） |
| `filter_reposts` | `true` | 是否过滤该分组的纯转推 |
| `media_mode` | `full` | 推送内容样式：`full`（完整图文）、`media_author`（仅媒体+作者与链接）、`media_only`（纯媒体无正文，仅发送含媒体推文） |
| `translate_enabled` | `false` | 是否对该分组推送的新推文启用 AI 翻译 |

## 排查定时订阅

- 在 INFO 日志按 `group_id` 查找分组。任务同步后，`next_at` 显示 Core 返回的下次触发时间（UTC+8）。暂停的分组即使被触发也会跳过检查。
- 「分组订阅检查开始」和「分组订阅检查完成」记录每轮执行。`reason` 区分间隔（`interval`）、每日定点（`daily:HH:MM`）和手动（`manual_command`）。
- `new_tweets` 是本轮入选推文数。每条推文对每个目标分别计数，`delivered` 仅包括平台完整接受的条次，`partial`、`failed`、`unknown` 和 `skipped` 分别表示部分成功、失败、结果未知和跳过投递。结果未知时不会自动重发。
- WARN 记录抓取、媒体准备和投递异常。DEBUG 可按 `status_id` 查看已读、跨源重复、超出上限、媒体策略和目标黑名单等跳过原因。

## 平台投递行为

插件不绑定特定 Adapter 名称，而是按 Core 返回的会话能力（`send.MessageFormats`）自动适配：

- **OneBot 11**：使用纯文本排版；同批推文达到合并阈值（默认 2 条）且会话支持合并转发时自动合并为转发节点发送；若平台明确拒收合并转发，自动回退逐条直发（仅针对明确拒收，发送状态未知时绝不重发）。
- **Telegram**：优先 Markdown 排版；单条推文含多张图片/视频时按每组最多 10 项组成原生相册发送；正文超长时按 UTF-16 长度安全拆段（上限 4096 / 媒体说明 1024）。
- **QQ 官方**：优先 Markdown 排版；若会话因权限或模板限制拒收 Markdown，自动降级纯文本重试一次，并在进程内记忆该会话的纯文本降级状态，减少后续重复拒收。
- **多目标推送优化**：同一分组推送到多个会话时，单条推文的媒体只向 Core 上传一次并复用返回的 `MediaRef`。
