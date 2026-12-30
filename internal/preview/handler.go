// Package preview 使用 AlonaBot 原生 p.Regex 在 Core 侧精准匹配推文状态链接并执行自动解析。
package preview

import (
	"log/slog"
	"strings"

	"github.com/AlonaBot/AlonaBot/sdk"
	"github.com/AlonaBot/AlonaBot/sdk/message"
	"github.com/AlonaBot/AlonaBot/sdk/send"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/query"
)

// Core 侧正则预过滤：仅唤醒含合法域名 /status/<数字> 链接的聊天消息，日常聊天零跨进程开销。
const statusLinkRoutePattern = `(?i)https?://(?:(?:www|mobile|m)\.)?(?:x\.com|twitter\.com|fxtwitter\.com|vxtwitter\.com|fixupx\.com|fixvx\.com)/[^\s]+/status(?:es)?/\d+`

// Register 登记推文链接自动解析路由（运行于 Core 文本匹配阶段，天然跳过命令且优先于 Agent）。
func Register(p *sdk.Plugin, svc *query.Service) {
	p.Regex(statusLinkRoutePattern).ID("tweet_link_preview").Handle(func(c *sdk.RegexContext) error {
		text := strings.TrimSpace(c.Text())
		if text == "" {
			return nil
		}
		links := model.ExtractStatusLinks(text)
		if len(links) == 0 {
			return nil
		}

		snap := svc.Runtime()
		snap.Snapshot = config.OverlaySession(snap.Snapshot, c.Config())
		if !snap.Preview.Enabled {
			slog.DebugContext(c, "推文链接自动解析未开启，已跳过", "sid", c.Session(), "links", len(links))
			return nil
		}
		_, chatType, chatID, _, _ := message.ParseSID(c.Session())
		tr := query.ReplyTarget{
			SendFn: func(content message.Content, opts ...send.Options) (*message.SendResult, error) {
				return c.Send(content, opts...)
			},
			MessageFormatsFn: c.MessageFormats,
		}
		return svc.PreviewLinks(c, tr, c.Session(), chatType, chatID, links, snap)
	})
}
