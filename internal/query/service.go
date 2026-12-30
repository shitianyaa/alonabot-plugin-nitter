// Package query 编排手动博主/单推查询（/推文、/推图）与推文链接自动解析。
package query

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk/message"
	"github.com/AlonaBot/AlonaBot/sdk/send"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/logtext"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/render"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/runenv"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/translate"
)

const previewDebounceWindow = time.Minute

// QueryRequest 描述一次手动 /推文 或 /推图 请求（支持用户名、主页链接或单推链接）。
type QueryRequest struct {
	SessionID      string
	UserID         string
	BypassCooldown bool // 管理员免冷却
	Username       string
	Limit          int // <=0 时使用配置默认值
	MediaOnly      bool
	MediaFilter    model.MediaKind // "" | MediaImage | MediaVideo
	Config         runenv.View     // 已叠加会话 Preset 的快照
}

// Service 协调手动查询、冷却限流、推文链接自动解析防抖与三平台投递。
type Service struct {
	Runtime    func() runenv.View
	Delivery   *delivery.Service
	Translator translate.Generator

	mu            sync.Mutex
	cooldowns     map[string]time.Time
	previewRecent map[string]time.Time
	now           func() time.Time
}

// NewService 创建查询与链接解析编排服务。
func NewService(rt func() runenv.View, del *delivery.Service, tr translate.Generator) *Service {
	return &Service{
		Runtime:       rt,
		Delivery:      del,
		Translator:    tr,
		cooldowns:     make(map[string]time.Time),
		previewRecent: make(map[string]time.Time),
		now:           time.Now,
	}
}

// ReplyTarget 是 L4 入口传给查询/解析编排层的会话回复适配器，避免入口层直接依赖 delivery 包。
type ReplyTarget struct {
	SendFn           func(content message.Content, opts ...send.Options) (*message.SendResult, error)
	MessageFormatsFn func(sid string) (*message.OutboundDescription, error)
}

func (r ReplyTarget) toTransport() delivery.ReplyTransport {
	return delivery.ReplyTransport{
		SendFn:           r.SendFn,
		MessageFormatsFn: r.MessageFormatsFn,
	}
}

// FetchAndDeliver 执行一次 /推文 或 /推图 查询并投递到当前会话。
func (s *Service) FetchAndDeliver(ctx context.Context, target ReplyTarget, req QueryRequest) (string, error) {
	tr := target.toTransport()
	start := time.Now()

	// 若输入的是单条推文状态链接，直接解析单推（不依赖被动自动解析是否开启）。
	if link, ok := model.ParseStatusLink(req.Username); ok {
		return s.fetchSingleStatusAndDeliver(ctx, tr, link, req, start)
	}

	user := model.NormalizeUsername(req.Username)
	if user == "" {
		return "请输入有效的公开用户名、博主主页链接或推文链接（例如 nasa 或 https://x.com/nasa）。", nil
	}
	if !req.BypassCooldown {
		if remain := s.checkCooldown(req.SessionID, req.UserID, req.Config.Query.Cooldown); remain > 0 {
			return fmt.Sprintf("操作过于频繁，请在 %.0f 秒后再试。", remain.Seconds()), nil
		}
	}

	limit := req.Limit
	if limit <= 0 {
		limit = req.Config.Query.DefaultLimit
	}
	if limit > 20 {
		limit = 20
	}

	router := req.Config.Router
	pages := source.QueryPages
	if req.MediaOnly || req.MediaFilter != "" {
		pages = source.MediaQueryPages
	}
	scan := router.FetchBlogger(ctx, user, source.FetchOptions{
		Count:         limit,
		MaxPages:      pages,
		FilterReposts: req.Config.Query.FilterReposts,
		SkipPlainText: req.MediaOnly || req.MediaFilter != "",
		MediaFilter:   req.MediaFilter,
	})
	if scan.Status == model.FetchFailed {
		errText := req.Config.SanitizeErr(scan.Err)
		slog.WarnContext(ctx, "查询 @"+user+" 失败"+logtext.Cause(scan.Err),
			"user", user, "media_only", req.MediaOnly, "attempts", scan.Attempts,
			"elapsed_ms", time.Since(start).Milliseconds(), "error", errText)
		return fmt.Sprintf("查询 @%s 失败：%s", user, errText), nil
	}

	tweets := filterSensitive(scan.Tweets, req.Config.Query.FilterSensitive)
	if len(tweets) == 0 {
		slog.InfoContext(ctx, "查询 @"+user+" 未找到符合条件的推文",
			"user", user, "media_only", req.MediaOnly, "scanned", len(scan.Tweets),
			"attempts", scan.Attempts, "elapsed_ms", time.Since(start).Milliseconds())
		if req.MediaOnly {
			return fmt.Sprintf("未找到 @%s 符合条件的带媒体推文。", user), nil
		}
		return fmt.Sprintf("未找到 @%s 符合条件的公开推文。", user), nil
	}
	if len(tweets) > limit {
		tweets = tweets[:limit]
	}

	if !req.BypassCooldown {
		s.recordCooldown(req.SessionID, req.UserID)
	}

	return s.deliverManualTweets(ctx, tr, tweets, req, start, "查询 @"+user, "user", user, "attempts", scan.Attempts), nil
}

func (s *Service) fetchSingleStatusAndDeliver(ctx context.Context, tr delivery.Transport, link model.StatusLink, req QueryRequest, start time.Time) (string, error) {
	if !req.BypassCooldown {
		if remain := s.checkCooldown(req.SessionID, req.UserID, req.Config.Query.Cooldown); remain > 0 {
			return fmt.Sprintf("操作过于频繁，请在 %.0f 秒后再试。", remain.Seconds()), nil
		}
	}
	router := req.Config.Router
	tw, provider, err := router.ResolveStatus(ctx, link, req.Config.Preview.PreferredSource)
	if err != nil {
		errText := req.Config.SanitizeErr(err)
		slog.WarnContext(ctx, "手动解析推文 "+link.StatusID+" 失败"+logtext.Cause(err),
			"status_id", link.StatusID, "elapsed_ms", time.Since(start).Milliseconds(), "error", errText)
		return fmt.Sprintf("解析推文失败：%s", errText), nil
	}
	if req.Config.Query.FilterSensitive && tw.Sensitive {
		slog.InfoContext(ctx, "手动解析推文 "+tw.ID+"，已过滤敏感内容", "status_id", tw.ID, "provider", provider)
		return "该推文带有敏感标记，已按当前设置过滤。", nil
	}
	if req.MediaOnly {
		if req.MediaFilter != "" && !tw.HasMediaOfKind(req.MediaFilter) {
			return "该推文不包含所选类型的媒体附件。", nil
		}
		if !tw.HasMedia() {
			return "该推文不包含图片或视频附件。", nil
		}
	}
	if !req.BypassCooldown {
		s.recordCooldown(req.SessionID, req.UserID)
	}

	return s.deliverManualTweets(ctx, tr, []model.Tweet{tw}, req, start, "手动解析推文 "+tw.ID+"（"+provider+"）", "status_id", tw.ID, "provider", provider), nil
}

func (s *Service) deliverManualTweets(ctx context.Context, tr delivery.Transport, tweets []model.Tweet, req QueryRequest, start time.Time, label string, attrs ...any) string {
	mediaCount := 0
	if req.Config.Translation.Enabled {
		translate.Enrich(ctx, s.Translator, tweets, translate.Options{
			Model:        req.Config.Translation.Model,
			Prompt:       req.Config.Translation.Prompt,
			BatchEnabled: req.Config.Translation.BatchEnabled,
			BatchSize:    req.Config.Translation.BatchSize,
		})
	}

	// /推图 视频 可在全局视频关闭时临时允许本次发视频，不修改共享配置。
	sendImg := req.Config.Media.SendImages
	sendVid := req.Config.Media.SendVideos
	if req.MediaOnly {
		if req.MediaFilter == model.MediaVideo {
			sendVid = true
			sendImg = false
		} else if req.MediaFilter == model.MediaImage {
			sendImg = true
			sendVid = false
		} else {
			sendImg = true
		}
	}

	dl := req.Config.Downloader
	items := make([]delivery.Item, 0, len(tweets))
	var cleanups []func()
	defer func() {
		for _, fn := range cleanups {
			fn()
		}
	}()

	for _, tw := range tweets {
		var files []delivery.MediaFile
		var mediaErr error
		if sendImg || sendVid {
			downloaded, cleanup, dlErr := dl.PrepareTweet(ctx, tw, media.PrepareOptions{
				SendImages:     sendImg,
				SendVideos:     sendVid,
				Quality:        req.Config.Media.Quality,
				MaxDurationSec: req.Config.Media.MaxVideoDurationSecond,
				MaxSizeBytes:   req.Config.Media.MaxSizeBytes,
				TempDir:        req.Config.TempDir,
			})
			cleanups = append(cleanups, cleanup)
			mediaErr = dlErr
			if dlErr != nil {
				slog.WarnContext(ctx, "推文 "+tw.ID+" 媒体下载失败"+logtext.Cause(dlErr)+"，继续投递可用内容",
					"status_id", tw.ID, "error", req.Config.SanitizeErr(dlErr))
			}
			for _, f := range downloaded {
				files = append(files, delivery.MediaFile{Kind: f.Kind, Path: f.Path, MIME: f.MIME})
			}
		}
		mediaCount += len(files)
		rendered := render.FormatTweet(tw, render.Options{
			MediaMode:                  model.MediaModeFull,
			OmitStatusURL:              false,
			HideOriginalWhenTranslated: !req.Config.Translation.ShowOriginal,
			HideSensitiveQuote:         req.Config.Query.FilterSensitive,
		})
		items = append(items, delivery.Item{Rendered: rendered, Files: files, MediaErr: mediaErr})
	}

	outcomes := s.Delivery.Deliver(ctx, tr, req.SessionID, items, delivery.Options{
		MergeThreshold: req.Config.Delivery.MergeTweetThreshold,
		ItemInterval:   req.Config.Delivery.ManualSendInterval,
	})
	accepted, partial, unknown, failed, pending, skipped := 0, 0, 0, 0, 0, 0
	for _, o := range outcomes {
		switch o.Status {
		case model.DeliveryAccepted:
			accepted++
		case model.DeliveryPartial:
			partial++
		case model.DeliveryUnknown:
			unknown++
		case model.DeliveryPending:
			pending++
		case model.DeliverySkipped:
			skipped++
		default:
			failed++
		}
	}
	elapsed := time.Since(start).Milliseconds()
	summary := fmt.Sprintf("%s，获取 %d 条，成功投递 %d 条，准备媒体 %d 个", label, len(tweets), accepted, mediaCount)
	for _, v := range []struct {
		label string
		n     int
	}{{"部分送达", partial}, {"回执未知", unknown}, {"失败", failed}, {"未提交", pending}, {"跳过", skipped}} {
		if v.n > 0 {
			summary += fmt.Sprintf("，%s %d 条", v.label, v.n)
		}
	}
	write := slog.InfoContext
	if accepted != len(tweets) {
		write = slog.WarnContext
	}
	attrs = append(attrs, "media_only", req.MediaOnly, "tweets", len(tweets), "media", mediaCount, "delivered", accepted, "partial", partial, "unknown", unknown, "failed", failed, "pending", pending, "skipped", skipped, "elapsed_ms", elapsed)
	write(ctx, summary+fmt.Sprintf("，耗时 %d 毫秒", elapsed), attrs...)
	if accepted+partial > 0 {
		return ""
	}
	if unknown > 0 {
		return "平台未确认消息是否送达，为避免重复推送，本次不重发。"
	}
	if skipped == len(tweets) {
		return "已获取推文，但没有可投递的内容。"
	}
	return "已获取推文，但消息未能送达。"
}

// PreviewLinks 对聊天中合法的推文链接执行自动解析与投递；仅在发送成功后登记防抖。
func (s *Service) PreviewLinks(ctx context.Context, target ReplyTarget, sid string, chatType message.ChatType, chatID string, links []model.StatusLink, cfg runenv.View) error {
	tr := target.toTransport()
	if !cfg.Preview.Enabled || len(links) == 0 {
		return nil
	}
	if chatType == message.ChatGroup && !groupAllowed(cfg.Preview.GroupMode, cfg.Preview.Groups, sid, chatID) {
		slog.DebugContext(ctx, "推文链接自动解析命中群聊过滤规则，已跳过",
			"sid", sid, "group_mode", cfg.Preview.GroupMode)
		return nil
	}

	router := cfg.Router
	dl := cfg.Downloader
	for _, link := range links[:min(3, len(links))] {
		if ctx.Err() != nil {
			return nil
		}
		if s.isPreviewDebounced(sid, link.StatusID) {
			slog.DebugContext(ctx, "推文 "+link.StatusID+" 已在本会话解析，跳过重复链接", "sid", sid, "status_id", link.StatusID)
			continue
		}
		start := time.Now()
		tw, provider, err := router.ResolveStatus(ctx, link, cfg.Preview.PreferredSource)
		if err != nil {
			slog.WarnContext(ctx, "自动解析推文 "+link.StatusID+" 失败"+logtext.Cause(err),
				"sid", sid, "status_id", link.StatusID, "elapsed_ms", time.Since(start).Milliseconds(),
				"error", cfg.SanitizeErr(err))
			continue
		}
		if cfg.Query.FilterSensitive && tw.Sensitive {
			slog.DebugContext(ctx, "自动解析推文 "+tw.ID+"，已过滤敏感内容",
				"sid", sid, "status_id", tw.ID, "provider", provider)
			continue
		}
		if cfg.Translation.Enabled {
			list := []model.Tweet{tw}
			translate.Enrich(ctx, s.Translator, list, translate.Options{
				Model:        cfg.Translation.Model,
				Prompt:       cfg.Translation.Prompt,
				BatchEnabled: false,
			})
			tw = list[0]
		}

		// 链接解析随推文附带图片与视频（仅受时长和体积上限约束），不修改共享开关。
		downloaded, cleanup, dlErr := dl.PrepareTweet(ctx, tw, media.PrepareOptions{
			SendImages:     true,
			SendVideos:     true,
			Quality:        cfg.Media.Quality,
			MaxDurationSec: cfg.Media.MaxVideoDurationSecond,
			MaxSizeBytes:   cfg.Media.MaxSizeBytes,
			TempDir:        cfg.TempDir,
		})
		if dlErr != nil {
			slog.WarnContext(ctx, "自动解析推文 "+tw.ID+" 媒体下载失败"+logtext.Cause(dlErr)+"，继续投递可用内容",
				"status_id", tw.ID, "error", cfg.SanitizeErr(dlErr))
		}
		files := make([]delivery.MediaFile, 0, len(downloaded))
		for _, f := range downloaded {
			files = append(files, delivery.MediaFile{Kind: f.Kind, Path: f.Path, MIME: f.MIME})
		}

		rendered := render.FormatTweet(tw, render.Options{
			MediaMode:                  model.MediaModeFull,
			OmitStatusURL:              false,
			HideOriginalWhenTranslated: !cfg.Translation.ShowOriginal,
			HideSensitiveQuote:         cfg.Query.FilterSensitive,
		})
		outcomes := s.Delivery.Deliver(ctx, tr, sid, []delivery.Item{{Rendered: rendered, Files: files, MediaErr: dlErr}}, delivery.Options{})
		cleanup()

		out := delivery.Outcome{Status: model.DeliveryUnknown}
		if len(outcomes) > 0 {
			out = outcomes[0]
		}
		if out.Status == model.DeliveryAccepted || out.Status == model.DeliveryPartial {
			s.recordPreviewDebounce(sid, link.StatusID)
		}
		write := slog.InfoContext
		if out.Status != model.DeliveryAccepted {
			write = slog.WarnContext
		}
		elapsed := time.Since(start).Milliseconds()
		write(ctx, fmt.Sprintf("自动解析推文 %s（%s），%s%s，准备媒体 %d 个，耗时 %d 毫秒", tw.ID, provider, logtext.Status(out.Status), logtext.Cause(out.Err), len(files), elapsed),
			"sid", sid, "status_id", tw.ID, "provider", provider, "status", out.Status, "error", cfg.SanitizeErr(out.Err), "media", len(files), "elapsed_ms", elapsed)
	}
	return nil
}

func groupAllowed(mode string, list []string, sid, chatID string) bool {
	matched := false
	for _, entry := range list {
		e := strings.TrimSpace(entry)
		if e == "" {
			continue
		}
		if e == sid || (chatID != "" && e == chatID) {
			matched = true
			break
		}
	}
	switch mode {
	case "whitelist":
		return matched
	case "blacklist":
		return !matched
	default:
		return true
	}
}

func filterSensitive(tweets []model.Tweet, skipSensitive bool) []model.Tweet {
	if !skipSensitive {
		return tweets
	}
	out := make([]model.Tweet, 0, len(tweets))
	for _, tw := range tweets {
		if tw.Sensitive {
			continue
		}
		out = append(out, tw)
	}
	return out
}

func (s *Service) checkCooldown(sid, uid string, cd time.Duration) time.Duration {
	if cd <= 0 {
		return 0
	}
	key := sid + "|" + uid
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.cooldowns[key]; ok {
		if elapsed := now.Sub(last); elapsed < cd {
			return cd - elapsed
		}
	}
	return 0
}

func (s *Service) recordCooldown(sid, uid string) {
	key := sid + "|" + uid
	now := s.now()
	s.mu.Lock()
	s.cooldowns[key] = now
	s.mu.Unlock()
}

func (s *Service) isPreviewDebounced(sid, statusID string) bool {
	key := sid + "|" + statusID
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if exp, ok := s.previewRecent[key]; ok && now.Before(exp) {
		return true
	}
	return false
}

func (s *Service) recordPreviewDebounce(sid, statusID string) {
	key := sid + "|" + statusID
	now := s.now()
	s.mu.Lock()
	s.previewRecent[key] = now.Add(previewDebounceWindow)
	if len(s.previewRecent) > 512 {
		for k, exp := range s.previewRecent {
			if now.After(exp) {
				delete(s.previewRecent, k)
			}
		}
	}
	s.mu.Unlock()
}
