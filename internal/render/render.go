// Package render 负责推文正文、引用、译文与指令帮助的平台中立排版（不碰网络与 SDK 发送）。
package render

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

// Options 控制单条推文的展示样式。
type Options struct {
	MediaMode                  model.MediaMode
	OmitStatusURL              bool
	HideOriginalWhenTranslated bool
	HideSensitiveQuote         bool
}

// RenderedTweet 保存纯文本、Markdown 与降级纯链接三种呈现形式，供投递层按平台能力选用。
type RenderedTweet struct {
	Tweet        model.Tweet
	PlainText    string
	MarkdownText string
	LinkOnlyText string
	SuppressText bool // 仅媒体（不含文字）模式下为 true
}

var beijing = time.FixedZone("UTC+8", 8*60*60)

// 来源没有可解析的时间时，才从现代 X Snowflake ID 提取毫秒时间。
func publishedText(t model.Tweet) string {
	published := t.PublishedAt
	if published.IsZero() {
		id, err := strconv.ParseUint(t.ID, 10, 63)
		if err != nil || len(t.ID) < 15 || t.ID[0] == '0' {
			return ""
		}
		const twitterEpochMS = 1288834974657
		published = time.UnixMilli(int64(id>>22) + twitterEpochMS)
		if published.After(time.Now().Add(time.Minute)) {
			return ""
		}
	}
	return published.In(beijing).Format("2006-01-02 15:04") + "（北京时间）"
}

// FormatTweet 按选项生成单条推文的纯文本和 Markdown 排版。
func FormatTweet(t model.Tweet, opts Options) RenderedTweet {
	statusURL := t.URL
	if statusURL == "" && t.ID != "" {
		statusURL = model.CanonicalStatusURL(t.EffectiveAuthor(), t.ID)
	}
	authorDisplay := formatAuthor(t)
	linkOnly := authorDisplay
	if statusURL != "" {
		linkOnly = fmt.Sprintf("%s\n%s", authorDisplay, statusURL)
	}

	switch opts.MediaMode {
	case model.MediaModeOnly:
		return RenderedTweet{
			Tweet:        t,
			LinkOnlyText: linkOnly,
			SuppressText: true,
		}
	case model.MediaModeAuthor:
		plain := authorDisplay
		md := fmt.Sprintf("**%s**", escapeMD(authorDisplay))
		if !opts.OmitStatusURL && statusURL != "" {
			plain += "\n" + statusURL
			md += fmt.Sprintf("\n[查看原推](%s)", statusURL)
		}
		return RenderedTweet{
			Tweet:        t,
			PlainText:    plain,
			MarkdownText: md,
			LinkOnlyText: linkOnly,
		}
	}

	var plainParts []string
	var mdParts []string

	// 1. 头部：作者、转推标记与时间
	headerPlain := authorDisplay
	headerMD := fmt.Sprintf("**%s**", escapeMD(authorDisplay))
	if t.IsRepost && t.RepostedBy != "" {
		headerPlain = fmt.Sprintf("🔁 @%s 转推了 %s", t.RepostedBy, authorDisplay)
		headerMD = fmt.Sprintf("🔁 `@%s` 转推了 **%s**", t.RepostedBy, escapeMD(authorDisplay))
	}
	if stamp := publishedText(t); stamp != "" {
		headerPlain += " · " + stamp
		headerMD += " · " + stamp
	}
	plainParts = append(plainParts, headerPlain)
	mdParts = append(mdParts, headerMD)

	// 2. 正文与译文
	bodyText := strings.TrimSpace(t.Text)
	transText := strings.TrimSpace(t.TranslatedText)
	if transText != "" {
		if opts.HideOriginalWhenTranslated {
			plainParts = append(plainParts, transText)
			mdParts = append(mdParts, transText)
		} else {
			if bodyText != "" {
				plainParts = append(plainParts, bodyText)
				mdParts = append(mdParts, bodyText)
			}
			plainParts = append(plainParts, "【译文】\n"+transText)
			mdParts = append(mdParts, "**译文**\n"+transText)
		}
	} else if bodyText != "" {
		plainParts = append(plainParts, bodyText)
		mdParts = append(mdParts, bodyText)
	}

	// 3. 引用推文
	if q := t.Quote; q != nil {
		if opts.HideSensitiveQuote && q.Sensitive {
			plainParts = append(plainParts, "引用推文已隐藏（含敏感标记）")
			mdParts = append(mdParts, "> 引用推文已隐藏（含敏感标记）")
		} else {
			qHeader := "引用"
			if q.AuthorUsername != "" {
				qHeader = "引用 @" + q.AuthorUsername
			}
			qBody := strings.TrimSpace(q.Text)
			if q.TranslatedText != "" {
				if opts.HideOriginalWhenTranslated {
					qBody = q.TranslatedText
				} else if qBody != "" {
					qBody = qBody + "\n【译文】" + q.TranslatedText
				} else {
					qBody = q.TranslatedText
				}
			}
			if qBody != "" {
				plainParts = append(plainParts, qHeader+"：\n"+qBody)
				mdParts = append(mdParts, "> **"+escapeMD(qHeader)+"**\n> "+strings.ReplaceAll(qBody, "\n", "\n> "))
			} else if q.URL != "" {
				plainParts = append(plainParts, qHeader+"："+q.URL)
				mdParts = append(mdParts, fmt.Sprintf("> [%s](%s)", escapeMD(qHeader), q.URL))
			}
		}
	}

	// 4. 原推链接
	if !opts.OmitStatusURL && statusURL != "" {
		plainParts = append(plainParts, statusURL)
		mdParts = append(mdParts, fmt.Sprintf("[查看原推](%s)", statusURL))
	}

	return RenderedTweet{
		Tweet:        t,
		PlainText:    strings.Join(plainParts, "\n\n"),
		MarkdownText: strings.Join(mdParts, "\n\n"),
		LinkOnlyText: linkOnly,
	}
}

// HelpPlainText 返回指令帮助纯文本（当核心渲染服务不可用时使用）。
func HelpPlainText() string {
	return strings.Join([]string{
		"🐦 推文订阅指令帮助",
		"",
		"【公开查询】",
		"/推文 <用户名或链接> [数量] — 查询博主最近推文或解析单条推文",
		"/推图 <用户名或链接> [数量] [图片/视频] — 筛选带媒体推文或单推媒体",
		"/推文帮助 — 查看本帮助",
		"（开启推文链接自动解析后，聊天发送 X/Twitter 链接将自动解析）",
		"",
		"【管理员运维】",
		"/推文检查 [分组名] — 立即检查指定分组并推送新帖",
		"/推文暂停 [分组名] — 暂停指定分组或全部推送",
		"/推文恢复 [分组名] — 解除暂停并重建基线",
		"/推文清理 [分组名] — 重置已读记录与扫描水位",
		"/推文黑名单 查看/添加/删除 ... — 维护本会话跨分组作者黑名单",
		"/博主导入 <用户名[,用户名]> [分组名] — 批量添加博主到分组",
		"/博主导出 [分组名] — 导出博主订阅列表",
	}, "\n")
}

// HelpHTML 返回供 AlonaBot sdk/render 渲染成图片卡片的简洁 HTML 帮助页。
func HelpHTML() string {
	return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<style>
  body { margin: 0; padding: 24px; width: 680px; background: #0f172a; color: #e2e8f0; font-family: "PingFang SC", "Microsoft YaHei", sans-serif; }
  .card { background: #1e293b; border: 1px solid #334155; border-radius: 16px; padding: 24px 28px; }
  h1 { margin: 0 0 6px; font-size: 24px; color: #38bdf8; }
  .sub { margin: 0 0 20px; font-size: 13px; color: #94a3b8; }
  h2 { margin: 18px 0 10px; font-size: 15px; color: #cbd5e1; border-left: 3px solid #38bdf8; padding-left: 10px; }
  table { width: 100%; border-collapse: collapse; font-size: 14px; }
  td { padding: 7px 6px; border-bottom: 1px solid #334155; vertical-align: top; }
  td.cmd { width: 46%; font-family: ui-monospace, Consolas, monospace; color: #7dd3fc; font-weight: 600; }
  td.desc { color: #e2e8f0; }
  .foot { margin-top: 16px; font-size: 12px; color: #94a3b8; }
</style>
</head>
<body>
  <div class="card">
    <h1>推文订阅 · 指令帮助</h1>
    <p class="sub">支持 FxTwitter / VxTwitter / 自建 Nitter &amp; Shitter · 适配 OneBot / Telegram / QQ 官方</p>
    <h2>公开查询</h2>
    <table>
      <tr><td class="cmd">/推文 &lt;用户名或链接&gt; [数量]</td><td class="desc">查询博主最近推文或解析单条推文</td></tr>
      <tr><td class="cmd">/推图 &lt;用户名或链接&gt; [数量] [图片/视频]</td><td class="desc">筛选带图片或视频的推文</td></tr>
      <tr><td class="cmd">/推文帮助</td><td class="desc">查看指令帮助卡片</td></tr>
    </table>
    <h2>管理员运维</h2>
    <table>
      <tr><td class="cmd">/推文检查 [分组名]</td><td class="desc">立即检查分组并推送新帖</td></tr>
      <tr><td class="cmd">/推文暂停 / /推文恢复 [分组名]</td><td class="desc">暂停或恢复推送（恢复重建基线）</td></tr>
      <tr><td class="cmd">/推文清理 [分组名]</td><td class="desc">重置已读记录与扫描水位</td></tr>
      <tr><td class="cmd">/推文黑名单 查看|添加|删除</td><td class="desc">按目标会话维护跨分组作者黑名单</td></tr>
      <tr><td class="cmd">/博主导入 &lt;用户名,...&gt; [分组名]</td><td class="desc">批量导入博主到指定博主分组</td></tr>
      <tr><td class="cmd">/博主导出 [分组名]</td><td class="desc">导出博主分组订阅清单</td></tr>
    </table>
    <div class="foot">提示：分组参数与 List 订阅可在 AlonaBot WebUI 插件配置中直接增改并热生效。</div>
  </div>
</body>
</html>`
}

func formatAuthor(t model.Tweet) string {
	handle := t.EffectiveAuthor()
	name := strings.TrimSpace(t.AuthorName)
	if name != "" && handle != "" && !strings.EqualFold(name, handle) {
		return fmt.Sprintf("%s (@%s)", name, handle)
	}
	if handle != "" {
		return "@" + handle
	}
	return "X/Twitter"
}

func escapeMD(s string) string {
	replacer := strings.NewReplacer("*", "\\*", "_", "\\_", "`", "\\`", "[", "\\[", "]", "\\]")
	return replacer.Replace(s)
}
