// Package command 注册推文查询与订阅运维的全部 10 条聊天指令（薄入口，业务逻辑均在 L3）。
package command

import (
	"strconv"
	"strings"

	"github.com/AlonaBot/AlonaBot/sdk"
	"github.com/AlonaBot/AlonaBot/sdk/media"
	"github.com/AlonaBot/AlonaBot/sdk/message"
	"github.com/AlonaBot/AlonaBot/sdk/permission"
	sdkrender "github.com/AlonaBot/AlonaBot/sdk/render"
	"github.com/AlonaBot/AlonaBot/sdk/send"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/query"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/render"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/subscription"
)

type rawArgs struct {
	Raw string `arg:"text,raw"`
}

type optionalArgs struct {
	Raw string `arg:"text,raw" default:""`
}

// Register 注册全部公开查询与管理员运维指令。
func Register(p *sdk.Plugin, qSvc *query.Service, subSvc *subscription.Service) {
	// 1. 公开查询指令（3 条）
	p.Command("推文").Description("查询公开博主最近推文或解析单条推文链接：/推文 <用户名或链接> [数量]").Handle(func(c *sdk.CommandContext, a rawArgs) error {
		return handleManualQuery(c, qSvc, a.Raw, false)
	})

	p.Command("推图").Description("查询博主带媒体推文或解析单推媒体：/推图 <用户名或链接> [数量] [图片/视频]").Handle(func(c *sdk.CommandContext, a rawArgs) error {
		return handleManualQuery(c, qSvc, a.Raw, true)
	})

	p.Command("推文帮助").Description("查看推文订阅指令帮助").Handle(func(c *sdk.CommandContext) error {
		if img, err := sdkrender.Image(c, sdkrender.Request{HTML: render.HelpHTML()}); err == nil && len(img.ImageBytes) > 0 {
			if seg, imgErr := media.Image(c, img.ImageBytes); imgErr == nil {
				if _, sendErr := c.Send(seg); sendErr == nil {
					return nil
				}
			}
		}
		return c.Reply(render.HelpPlainText())
	})

	// 2. 管理员运维指令（7 条）
	p.Command("推文检查").Description("立即检查指定分组并推送新帖：/推文检查 [分组名]").Permission(permission.Admin).Handle(func(c *sdk.CommandContext, a optionalArgs) error {
		snap := subSvc.Runtime()
		group, msg := subscription.ResolveGroupForCheck(snap.Groups, c.Session(), strings.TrimSpace(a.Raw))
		if msg != "" {
			return c.Reply(msg)
		}
		report, err := subSvc.RunGroupCheck(c, snap, group, subscription.CheckOptions{
			Manual: true,
			Reason: "manual_command",
		})
		if err != nil {
			return c.Reply("检查失败：" + snap.SanitizeErr(err))
		}
		return c.Reply(report.FormatSummary())
	})

	p.Command("推文暂停").Description("暂停指定分组或全部推文推送：/推文暂停 [分组名]").Permission(permission.Admin).Handle(func(c *sdk.CommandContext, a optionalArgs) error {
		msg, err := subSvc.Pause(c, subSvc.Runtime().Snapshot, a.Raw)
		if err != nil {
			return err
		}
		return c.Reply(msg)
	})

	p.Command("推文恢复").Description("恢复推文推送并重建基线：/推文恢复 [分组名]").Permission(permission.Admin).Handle(func(c *sdk.CommandContext, a optionalArgs) error {
		msg, err := subSvc.Resume(c, subSvc.Runtime().Snapshot, a.Raw)
		if err != nil {
			return err
		}
		return c.Reply(msg)
	})

	p.Command("推文清理").Description("重置指定分组或全部分组的已读进度与水位：/推文清理 [分组名]").Permission(permission.Admin).Handle(func(c *sdk.CommandContext, a optionalArgs) error {
		msg, err := subSvc.ClearProgress(c, subSvc.Runtime().Snapshot, a.Raw)
		if err != nil {
			return err
		}
		return c.Reply(msg)
	})

	bl := p.Group("推文黑名单").Permission(permission.Admin)
	bl.Command("查看").Alias("list", "show", "查询").Description("查看作者黑名单：/推文黑名单 查看 [目标SID]").Handle(func(c *sdk.CommandContext, a optionalArgs) error {
		target := strings.TrimSpace(a.Raw)
		if target == "" {
			target = c.Session()
		}
		msg, err := subSvc.BlacklistList(c, target)
		if err != nil {
			return err
		}
		return c.Reply(msg)
	})
	bl.Command("添加").Alias("add", "增加").Description("添加作者到黑名单：/推文黑名单 添加 <作者...> [目标SID]").Handle(func(c *sdk.CommandContext, a rawArgs) error {
		authors, target := parseBlacklistArgs(a.Raw, c.Session())
		if len(authors) == 0 {
			return c.Reply("请提供要屏蔽的作者用户名，例如：/推文黑名单 添加 spam_user")
		}
		msg, err := subSvc.BlacklistAdd(c, target, authors)
		if err != nil {
			return err
		}
		return c.Reply(msg)
	})
	bl.Command("删除").Alias("remove", "del", "delete", "移除").Description("从黑名单移除作者：/推文黑名单 删除 <作者...> [目标SID]").Handle(func(c *sdk.CommandContext, a rawArgs) error {
		authors, target := parseBlacklistArgs(a.Raw, c.Session())
		if len(authors) == 0 {
			return c.Reply("请提供要移除的作者用户名，例如：/推文黑名单 删除 spam_user")
		}
		msg, err := subSvc.BlacklistRemove(c, target, authors)
		if err != nil {
			return err
		}
		return c.Reply(msg)
	})

	p.Command("博主导入").Description("批量导入博主到博主分组：/博主导入 <用户名[,用户名]> [分组名]").Permission(permission.Admin).Handle(func(c *sdk.CommandContext, a rawArgs) error {
		fields := strings.Fields(strings.TrimSpace(a.Raw))
		if len(fields) == 0 {
			return c.Reply("用法：/博主导入 用户名1,用户名2 [分组名]")
		}
		usersSpec := fields[0]
		groupName := ""
		if len(fields) >= 2 {
			groupName = strings.Join(fields[1:], " ")
		}
		msg, err := subSvc.ImportBloggers(c, subSvc.Runtime().Snapshot, []string{usersSpec}, groupName)
		if err != nil {
			return c.Reply("导入失败：" + err.Error())
		}
		return c.Reply(msg)
	})

	p.Command("博主导出").Description("导出指定或全部博主分组订阅清单：/博主导出 [分组名]").Permission(permission.Admin).Handle(func(c *sdk.CommandContext, a optionalArgs) error {
		return c.Reply(subSvc.ExportBloggers(subSvc.Runtime().Snapshot, a.Raw))
	})
}

func handleManualQuery(c *sdk.CommandContext, svc *query.Service, raw string, mediaOnly bool) error {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		if mediaOnly {
			return c.Reply("用法：/推图 <用户名或链接> [数量] [图片/视频]")
		}
		return c.Reply("用法：/推文 <用户名或链接> [数量]")
	}
	username := fields[0]
	limit := 0
	var mediaFilter model.MediaKind

	for _, tok := range fields[1:] {
		if n, err := strconv.Atoi(tok); err == nil && n > 0 && limit == 0 {
			limit = n
			continue
		}
		if mediaOnly {
			switch strings.ToLower(tok) {
			case "图片", "图", "image", "img", "photo":
				mediaFilter = model.MediaImage
			case "视频", "动图", "gif", "video":
				mediaFilter = model.MediaVideo
			}
		}
	}

	snap := svc.Runtime()
	snap.Snapshot = config.OverlaySession(snap.Snapshot, c.Config())
	tr := query.ReplyTarget{
		SendFn: func(content message.Content, opts ...send.Options) (*message.SendResult, error) {
			return c.Send(content, opts...)
		},
		MessageFormatsFn: c.MessageFormats,
	}
	reply, err := svc.FetchAndDeliver(c, tr, query.QueryRequest{
		SessionID:      c.Session(),
		UserID:         c.User(),
		BypassCooldown: c.Has(permission.Admin),
		Username:       username,
		Limit:          limit,
		MediaOnly:      mediaOnly,
		MediaFilter:    mediaFilter,
		Config:         snap,
	})
	if err != nil {
		return err
	}
	if reply != "" {
		return c.Reply(reply)
	}
	return nil
}

// parseBlacklistArgs 支持末尾携带完整目标 SID（含冒号）或逗号分隔多个作者名。
func parseBlacklistArgs(raw, defaultSID string) ([]string, string) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return nil, defaultSID
	}
	target := defaultSID
	if last := fields[len(fields)-1]; strings.Contains(last, ":") && len(fields) >= 2 {
		target = last
		fields = fields[:len(fields)-1]
	}
	var authors []string
	for _, f := range fields {
		for _, p := range strings.FieldsFunc(f, func(r rune) bool { return r == ',' || r == '，' }) {
			if s := strings.TrimSpace(p); s != "" {
				authors = append(authors, s)
			}
		}
	}
	return authors, target
}
