// Package delivery 基于 AlonaBot 能力声明统一适配 OneBot 11、Telegram 与 QQ 官方三平台投递。
package delivery

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/AlonaBot/AlonaBot/sdk/errcode"
	"github.com/AlonaBot/AlonaBot/sdk/media"
	"github.com/AlonaBot/AlonaBot/sdk/message"
	"github.com/AlonaBot/AlonaBot/sdk/send"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/render"
)

const (
	telegramAlbumLimit   = 10
	telegramCaptionUTF16 = 1024
	defaultForwardChunk  = 15
)

// UploadedMedia 表示已上传至 Core 媒体库的单条附件。
type UploadedMedia struct {
	Kind model.MediaKind
	Ref  *message.MediaRef
}

// MediaFile 描述待上传的本地临时媒体文件。
type MediaFile struct {
	Kind model.MediaKind
	Path string
	MIME string
}

// Item 是单条待投递的已排版推文及其媒体文件（多目标推送可预填 Preuploaded 复用 MediaRef）。
type Item struct {
	Rendered    render.RenderedTweet
	Files       []MediaFile
	Preuploaded []UploadedMedia
}

// PreuploadItems 将多目标共用的一批本地媒体提前上传一次至 Core，供所有目标会话复用 MediaRef。
func PreuploadItems(ctx context.Context, tr Transport, items []Item) []Item {
	out := make([]Item, len(items))
	copy(out, items)
	for i := range out {
		if len(out[i].Preuploaded) > 0 || len(out[i].Files) == 0 {
			continue
		}
		for _, f := range out[i].Files {
			if ctx.Err() != nil {
				break
			}
			ref, err := tr.Upload(ctx, f.Path, f.MIME)
			if err != nil {
				slog.WarnContext(ctx, "预上传推文媒体至 Core 失败",
					"tweet_id", out[i].Rendered.Tweet.ID, "error", err)
				continue
			}
			out[i].Preuploaded = append(out[i].Preuploaded, UploadedMedia{Kind: f.Kind, Ref: ref})
		}
	}
	return out
}

// Options 控制一次批次发送的合并、降级与节奏策略。
type Options struct {
	MergeThreshold             int
	ForwardRejectPlainFallback bool
	AllowForwardDirectFallback bool // 手动查询时，合并转发明确被拒可退逐条直发
	ItemInterval               time.Duration
}

// Outcome 记录单条推文在目标会话上的确定终态，Unknown 禁止重发。
type Outcome struct {
	TweetID    string
	Status     model.DeliveryStatus
	MessageRef string
	Err        error
}

// SessionCaps 是通过 send.MessageFormats 探测出的平台能力视图（零硬编码平台名）。
type SessionCaps struct {
	Forward      bool
	Markdown     bool
	Image        bool
	Video        bool
	AlbumMedia   bool // 检出 telegram.album 等连续相册组合能力
	TextLimit    int  // UTF-16 文本长度上限（0 表示未限制）
	CaptionLimit int  // 相册/媒体附言上限（UTF-16）
}

// Transport 抽象消息发送与能力查询，方便单测模拟 OneBot / Telegram / QQ 官方三平台。
type Transport interface {
	Send(ctx context.Context, sid string, content message.Content, opts ...send.Options) (*message.SendResult, error)
	MessageFormats(ctx context.Context, sid string) (*message.OutboundDescription, error)
	Upload(ctx context.Context, path, mime string) (*message.MediaRef, error)
}

// SDKTransport 使用 AlonaBot 原生 sdk/send 与 sdk/media。
type SDKTransport struct{}

func (SDKTransport) Send(ctx context.Context, sid string, content message.Content, opts ...send.Options) (*message.SendResult, error) {
	return send.To(ctx, sid, content, opts...)
}

func (SDKTransport) MessageFormats(ctx context.Context, sid string) (*message.OutboundDescription, error) {
	return send.MessageFormats(ctx, sid)
}

func (SDKTransport) Upload(ctx context.Context, path, mime string) (*message.MediaRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return media.Upload(ctx, f, mime)
}

// ReplyTransport 把当前会话回复（c.Send）包装为 Transport，保留命令自动回复上下文。
type ReplyTransport struct {
	SendFn           func(content message.Content, opts ...send.Options) (*message.SendResult, error)
	MessageFormatsFn func(sid string) (*message.OutboundDescription, error)
	UploadFn         func(ctx context.Context, path, mime string) (*message.MediaRef, error)
}

func (r ReplyTransport) Send(_ context.Context, _ string, content message.Content, opts ...send.Options) (*message.SendResult, error) {
	return r.SendFn(content, opts...)
}

func (r ReplyTransport) MessageFormats(_ context.Context, sid string) (*message.OutboundDescription, error) {
	return r.MessageFormatsFn(sid)
}

func (r ReplyTransport) Upload(ctx context.Context, path, mime string) (*message.MediaRef, error) {
	if r.UploadFn != nil {
		return r.UploadFn(ctx, path, mime)
	}
	return (SDKTransport{}).Upload(ctx, path, mime)
}

// Service 管理跨平台投递及 QQ 官方等会话的 Markdown 降级记忆。
type Service struct {
	markdownFallback sync.Map // map[sid]bool：该会话原生 Markdown 曾被拒绝，后续直接用纯文本
}

// NewService 创建投递服务实例。
func NewService() *Service {
	return &Service{}
}

// ProbeCaps 解析目标会话的出站格式能力。
func ProbeCaps(ctx context.Context, tr Transport, sid string) SessionCaps {
	caps := SessionCaps{Image: true, Video: true}
	desc, err := tr.MessageFormats(ctx, sid)
	if err != nil && desc == nil {
		slog.DebugContext(ctx, "未获取到会话出站能力声明，使用保守默认策略", "sid", sid, "error", err)
		return caps
	}
	if desc == nil {
		return caps
	}
	for _, f := range desc.Formats {
		switch f.Name {
		case "forward":
			caps.Forward = f.Status == message.SupportSupported
		case "markdown":
			caps.Markdown = f.Status == message.SupportSupported
		case "image":
			caps.Image = f.Status != message.SupportUnsupported
		case "video":
			caps.Video = f.Status != message.SupportUnsupported
		case "text":
			if f.TextLimit != nil && f.TextLimit.Max > 0 {
				caps.TextLimit = int(f.TextLimit.Max)
			}
		}
	}
	for _, rule := range desc.Combinations {
		if strings.Contains(strings.ToLower(rule.Name), "album") {
			caps.AlbumMedia = true
			caps.CaptionLimit = telegramCaptionUTF16
		}
	}
	return caps
}

// Deliver 向单个目标会话投递一批推文，并按推文返回精确三态回执。
func (s *Service) Deliver(ctx context.Context, tr Transport, sid string, items []Item, opts Options) []Outcome {
	if len(items) == 0 {
		return nil
	}
	caps := ProbeCaps(ctx, tr, sid)
	if _, fallback := s.markdownFallback.Load(sid); fallback {
		caps.Markdown = false
	}

	// 1. 优先复用预上传的 MediaRef（避免多目标重复上传），否则按平台支持现场上传。
	uploaded := make([][]UploadedMedia, len(items))
	for i, item := range items {
		if len(item.Preuploaded) > 0 {
			for _, u := range item.Preuploaded {
				if u.Kind == model.MediaImage && !caps.Image {
					continue
				}
				if (u.Kind == model.MediaVideo || u.Kind == model.MediaDynamic) && !caps.Video {
					continue
				}
				uploaded[i] = append(uploaded[i], u)
			}
			continue
		}
		for _, f := range item.Files {
			if ctx.Err() != nil {
				break
			}
			if f.Kind == model.MediaImage && !caps.Image {
				continue
			}
			if (f.Kind == model.MediaVideo || f.Kind == model.MediaDynamic) && !caps.Video {
				continue
			}
			ref, err := tr.Upload(ctx, f.Path, f.MIME)
			if err != nil {
				slog.WarnContext(ctx, "上传推文媒体至 Core 失败", "sid", sid, "tweet_id", item.Rendered.Tweet.ID, "error", err)
				continue
			}
			uploaded[i] = append(uploaded[i], UploadedMedia{Kind: f.Kind, Ref: ref})
		}
	}

	// 2. 支持合并转发（如 OneBot 11）且满足阈值时走合并转发分块。
	if caps.Forward && opts.MergeThreshold > 0 && len(items) >= opts.MergeThreshold {
		outcomes, rejectedAll := s.deliverForward(ctx, tr, sid, items, uploaded, opts)
		if !rejectedAll {
			return outcomes
		}
		// 仅在明确 SendRejected（确认未送达）时按策略降级；SendUnknown 绝不重发。
		if opts.AllowForwardDirectFallback {
			slog.WarnContext(ctx, "合并转发被平台拒收，自动降级逐条直发", "sid", sid, "count", len(items))
			return s.deliverDirect(ctx, tr, sid, caps, items, uploaded, opts)
		}
		if opts.ForwardRejectPlainFallback {
			slog.WarnContext(ctx, "合并转发被平台拒收，自动降级纯文本链接", "sid", sid, "count", len(items))
			return s.deliverPlainLinks(ctx, tr, sid, items)
		}
		return outcomes
	}

	// 3. 逐条直发（Telegram 相册 / QQ 官方 Markdown 降级 / OneBot 单条直发）。
	return s.deliverDirect(ctx, tr, sid, caps, items, uploaded, opts)
}

func (s *Service) deliverForward(ctx context.Context, tr Transport, sid string, items []Item, uploaded [][]UploadedMedia, opts Options) ([]Outcome, bool) {
	outcomes := make([]Outcome, len(items))
	allRejected := true

	for start := 0; start < len(items); start += defaultForwardChunk {
		end := min(start+defaultForwardChunk, len(items))
		var nodes []message.ForwardItem
		for i := start; i < end; i++ {
			chain := buildPlainMediaChain(items[i].Rendered, uploaded[i])
			if len(chain) == 0 {
				outcomes[i] = Outcome{TweetID: items[i].Rendered.Tweet.ID, Status: model.DeliverySkipped}
				continue
			}
			nodes = append(nodes, message.ForwardItem{Chain: chain})
		}
		if len(nodes) == 0 {
			continue
		}
		res, err := tr.Send(ctx, sid, message.Forward(nodes...))
		status := classifySendResult(res, err)
		if status != model.DeliveryRejected {
			allRejected = false
		}
		ref := ""
		if res != nil {
			ref = res.Ref()
		}
		for i := start; i < end; i++ {
			if outcomes[i].Status == model.DeliverySkipped {
				continue
			}
			outcomes[i] = Outcome{
				TweetID:    items[i].Rendered.Tweet.ID,
				Status:     status,
				MessageRef: ref,
				Err:        err,
			}
		}
		if status == model.DeliveryUnknown || status == model.DeliveryRejected {
			// 后续分块标记未尝试/失败，不再盲发。
			for j := end; j < len(items); j++ {
				outcomes[j] = Outcome{TweetID: items[j].Rendered.Tweet.ID, Status: model.DeliveryRejected, Err: err}
			}
			break
		}
	}
	return outcomes, allRejected
}

func (s *Service) deliverDirect(ctx context.Context, tr Transport, sid string, caps SessionCaps, items []Item, uploaded [][]UploadedMedia, opts Options) []Outcome {
	outcomes := make([]Outcome, len(items))
	for i, item := range items {
		if ctx.Err() != nil {
			outcomes[i] = Outcome{TweetID: item.Rendered.Tweet.ID, Status: model.DeliveryFailed, Err: ctx.Err()}
			continue
		}
		if i > 0 && opts.ItemInterval > 0 {
			select {
			case <-time.After(opts.ItemInterval):
			case <-ctx.Done():
				outcomes[i] = Outcome{TweetID: item.Rendered.Tweet.ID, Status: model.DeliveryFailed, Err: ctx.Err()}
				continue
			}
		}
		outcomes[i] = s.deliverOneDirect(ctx, tr, sid, &caps, item.Rendered, uploaded[i])
	}
	return outcomes
}

func (s *Service) deliverOneDirect(ctx context.Context, tr Transport, sid string, caps *SessionCaps, rendered render.RenderedTweet, mediaList []UploadedMedia) Outcome {
	tweetID := rendered.Tweet.ID
	if rendered.SuppressText && len(mediaList) == 0 {
		return Outcome{TweetID: tweetID, Status: model.DeliverySkipped}
	}

	// Telegram 路径：支持连续图片/视频自动组成相册，按 1024/4096 UTF-16 限额拆分。
	if caps.AlbumMedia {
		return s.deliverTelegram(ctx, tr, sid, caps, rendered, mediaList)
	}

	// QQ 官方路径：支持 Markdown 且无合并转发/相册；正文优先 Markdown（被拒自动降纯文本并记忆），媒体随后独立或按段发出。
	if caps.Markdown {
		return s.deliverMarkdownWithMedia(ctx, tr, sid, caps, rendered, mediaList)
	}

	// OneBot 11 / 通用纯文本路径：文本与图片合在同一消息链，视频独立成段（由 Adapter 规划），保留片段下标回执。
	chain := buildPlainMediaChain(rendered, mediaList)
	if len(chain) == 0 {
		return Outcome{TweetID: tweetID, Status: model.DeliverySkipped}
	}
	res, err := tr.Send(ctx, sid, chain, send.Options{KeepSegmentIndexes: true})
	return outcomeFromResult(tweetID, res, err)
}

func (s *Service) deliverTelegram(ctx context.Context, tr Transport, sid string, caps *SessionCaps, rendered render.RenderedTweet, mediaList []UploadedMedia) Outcome {
	tweetID := rendered.Tweet.ID
	text := rendered.MarkdownText
	if !caps.Markdown {
		text = rendered.PlainText
	}
	limit := caps.TextLimit
	if limit <= 0 {
		limit = 4096
	}
	captionLimit := caps.CaptionLimit
	if captionLimit <= 0 {
		captionLimit = telegramCaptionUTF16
	}

	// 1. 若有正文且（无媒体 或 正文超过相册 caption 上限），先分段发送正文。
	sentText := false
	var lastOut Outcome
	if !rendered.SuppressText && strings.TrimSpace(text) != "" && (len(mediaList) == 0 || utf16Len(text) > captionLimit) {
		chunks := splitUTF16(text, limit)
		for _, chunk := range chunks {
			out := s.sendTextOrMarkdown(ctx, tr, sid, caps, chunk, rendered.PlainText)
			lastOut = out
			if out.Status != model.DeliveryAccepted {
				return out
			}
		}
		sentText = true
	}

	if len(mediaList) == 0 {
		if sentText {
			return lastOut
		}
		return Outcome{TweetID: tweetID, Status: model.DeliverySkipped}
	}

	// 2. 分批发送媒体（每批最多 10 个组成 Telegram 相册）；若正文未发且未超 caption 上限，附在首个媒体上。
	for start := 0; start < len(mediaList); start += telegramAlbumLimit {
		end := min(start+telegramAlbumLimit, len(mediaList))
		var chain message.Chain
		if start == 0 && !sentText && !rendered.SuppressText && strings.TrimSpace(rendered.PlainText) != "" {
			// 短正文随首个媒体发出，避免拆成两条消息。
			firstSeg := mediaSegmentWithCaption(mediaList[start], rendered.PlainText)
			chain = append(chain, firstSeg)
			for _, m := range mediaList[start+1 : end] {
				chain = append(chain, mediaSegment(m))
			}
		} else {
			for _, m := range mediaList[start:end] {
				chain = append(chain, mediaSegment(m))
			}
		}
		res, err := tr.Send(ctx, sid, chain, send.Options{KeepSegmentIndexes: true})
		out := outcomeFromResult(tweetID, res, err)
		lastOut = out
		if out.Status != model.DeliveryAccepted {
			return out
		}
	}
	return lastOut
}

func (s *Service) deliverMarkdownWithMedia(ctx context.Context, tr Transport, sid string, caps *SessionCaps, rendered render.RenderedTweet, mediaList []UploadedMedia) Outcome {
	tweetID := rendered.Tweet.ID
	var lastOut Outcome
	hasText := !rendered.SuppressText && strings.TrimSpace(rendered.MarkdownText) != ""
	if hasText {
		out := s.sendTextOrMarkdown(ctx, tr, sid, caps, rendered.MarkdownText, rendered.PlainText)
		lastOut = out
		if out.Status != model.DeliveryAccepted {
			return out
		}
	}
	for _, m := range mediaList {
		res, err := tr.Send(ctx, sid, message.Chain{mediaSegment(m)})
		out := outcomeFromResult(tweetID, res, err)
		if !hasText {
			lastOut = out
		}
		if out.Status == model.DeliveryUnknown {
			return out
		}
		if out.Status != model.DeliveryAccepted && !hasText {
			return out
		}
	}
	if !hasText && len(mediaList) == 0 {
		return Outcome{TweetID: tweetID, Status: model.DeliverySkipped}
	}
	return lastOut
}

func (s *Service) sendTextOrMarkdown(ctx context.Context, tr Transport, sid string, caps *SessionCaps, mdText, plainText string) Outcome {
	if caps.Markdown {
		md := message.Markdown(mdText)
		res, err := tr.Send(ctx, sid, md)
		status := classifySendResult(res, err)
		if status == model.DeliveryAccepted || status == model.DeliveryUnknown {
			return outcomeFromResult("", res, err)
		}
		// Markdown 被平台拒绝或报不支持/无权限时，立即退纯文本并记住该会话降级状态。
		code := errcode.Of(err)
		if code == errcode.Unsupported || code == errcode.PermissionDenied || status == model.DeliveryRejected {
			slog.InfoContext(ctx, "目标会话拒绝原生 Markdown，已自动降级纯文本并记忆", "sid", sid, "code", code.String())
			caps.Markdown = false
			s.markdownFallback.Store(sid, true)
			fallback := plainText
			if strings.TrimSpace(fallback) == "" {
				fallback = md.PlainText().Text
			}
			res2, err2 := tr.Send(ctx, sid, message.Text(fallback))
			return outcomeFromResult("", res2, err2)
		}
		return outcomeFromResult("", res, err)
	}
	res, err := tr.Send(ctx, sid, message.Text(plainText))
	return outcomeFromResult("", res, err)
}

func (s *Service) deliverPlainLinks(ctx context.Context, tr Transport, sid string, items []Item) []Outcome {
	lines := make([]string, 0, len(items))
	for _, item := range items {
		if link := strings.TrimSpace(item.Rendered.LinkOnlyText); link != "" {
			lines = append(lines, link)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	res, err := tr.Send(ctx, sid, message.Text("以下推文合并转发受限，已改为链接：\n\n"+strings.Join(lines, "\n\n")))
	status := classifySendResult(res, err)
	ref := ""
	if res != nil {
		ref = res.Ref()
	}
	outcomes := make([]Outcome, len(items))
	for i, item := range items {
		outcomes[i] = Outcome{
			TweetID:    item.Rendered.Tweet.ID,
			Status:     status,
			MessageRef: ref,
			Err:        err,
		}
	}
	return outcomes
}

func buildPlainMediaChain(rendered render.RenderedTweet, mediaList []UploadedMedia) message.Chain {
	var chain message.Chain
	if !rendered.SuppressText && strings.TrimSpace(rendered.PlainText) != "" {
		chain = append(chain, message.Text(rendered.PlainText))
	}
	for _, m := range mediaList {
		chain = append(chain, mediaSegment(m))
	}
	return chain
}

func mediaSegment(m UploadedMedia) message.Segment {
	if m.Kind == model.MediaVideo || m.Kind == model.MediaDynamic {
		return message.Video(m.Ref.Source())
	}
	return message.Image(m.Ref.Source())
}

func mediaSegmentWithCaption(m UploadedMedia, caption string) message.Segment {
	if m.Kind == model.MediaVideo || m.Kind == model.MediaDynamic {
		seg := message.Video(m.Ref.Source())
		seg.Caption = caption
		return seg
	}
	seg := message.Image(m.Ref.Source())
	seg.Caption = caption
	return seg
}

func outcomeFromResult(tweetID string, res *message.SendResult, err error) Outcome {
	ref := ""
	if res != nil {
		ref = res.Ref()
	}
	return Outcome{
		TweetID:    tweetID,
		Status:     classifySendResult(res, err),
		MessageRef: ref,
		Err:        err,
	}
}

func classifySendResult(res *message.SendResult, err error) model.DeliveryStatus {
	if res != nil {
		switch res.Status {
		case message.SendAccepted:
			return model.DeliveryAccepted
		case message.SendRejected:
			return model.DeliveryRejected
		case message.SendPartial:
			// 部分段成功时检查是否已有任意段被平台接受；若有则按部分成功（不可盲目重发整条）。
			for _, p := range res.PartResults {
				if p.Status == message.PartAccepted {
					return model.DeliveryPartial
				}
				if p.Status == message.PartUnknown {
					return model.DeliveryUnknown
				}
			}
			return model.DeliveryRejected
		case message.SendUnknown:
			return model.DeliveryUnknown
		}
	}
	if err == nil {
		return model.DeliveryAccepted
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return model.DeliveryUnknown
	}
	switch errcode.Of(err) {
	case errcode.InvalidArgument, errcode.Unsupported, errcode.PermissionDenied, errcode.FailedPrecondition, errcode.NotFound:
		return model.DeliveryRejected
	default:
		return model.DeliveryUnknown
	}
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func splitUTF16(text string, limit int) []string {
	if limit <= 0 || utf16Len(text) <= limit {
		return []string{text}
	}
	var chunks []string
	var cur strings.Builder
	curLen := 0
	for _, r := range text {
		rLen := 1
		if r > 0xFFFF {
			rLen = 2
		}
		if curLen+rLen > limit && cur.Len() > 0 {
			chunks = append(chunks, cur.String())
			cur.Reset()
			curLen = 0
		}
		cur.WriteRune(r)
		curLen += rLen
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}
