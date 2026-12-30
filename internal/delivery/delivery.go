// Package delivery 基于 AlonaBot 能力声明统一适配 OneBot 11、Telegram 与 QQ 官方三平台投递。
package delivery

import (
	"context"
	"errors"
	"fmt"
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

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/logtext"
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
	MediaErr    error // 有附件准备失败，正文成功时应计为部分送达。
}

// UploadFiles 在提交消息前上传附件，保留成功结果并返回第一个错误。
func UploadFiles(ctx context.Context, tr Transport, files []MediaFile) ([]UploadedMedia, error) {
	var uploaded []UploadedMedia
	var firstErr error
	for _, f := range files {
		if ctx.Err() != nil {
			return uploaded, ctx.Err()
		}
		ref, err := tr.Upload(ctx, f.Path, f.MIME)
		if err == nil && ref == nil {
			err = errors.New("媒体上传未返回引用")
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		uploaded = append(uploaded, UploadedMedia{Kind: f.Kind, Ref: ref})
	}
	return uploaded, firstErr
}

// Options 控制一次批次发送的合并、降级与节奏策略。
type Options struct {
	MergeThreshold int
	ItemInterval   time.Duration
	// TrackAttempt 在即将提交时传 true，仅在确认拒收且准备降级时传 false。
	TrackAttempt func(ids []string, sending bool) error
}

// Outcome 记录单条推文在目标会话上的结果，Pending 尚未提交，Unknown 禁止重发。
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
	mediaErr := make([]error, len(items))
	for i, item := range items {
		mediaErr[i] = item.MediaErr
		for _, u := range item.Preuploaded {
			if caps.supports(u.Kind) {
				uploaded[i] = append(uploaded[i], u)
			}
		}
		var files []MediaFile
		for _, f := range item.Files {
			if caps.supports(f.Kind) {
				files = append(files, f)
			}
		}
		refs, err := UploadFiles(ctx, tr, files)
		uploaded[i] = append(uploaded[i], refs...)
		if err != nil {
			slog.WarnContext(ctx, logtext.Prefix(ctx)+"推文 "+item.Rendered.Tweet.ID+" 媒体上传失败"+logtext.Cause(err), "tweet_id", item.Rendered.Tweet.ID)
			mediaErr[i] = err
		}
	}
	var results []Outcome
	if caps.Forward && opts.MergeThreshold > 0 && len(items) >= opts.MergeThreshold {
		results = s.deliverForward(ctx, tr, sid, caps, items, uploaded, opts)
	} else {
		results = s.deliverDirect(ctx, tr, sid, caps, items, uploaded, opts)
	}
	for i, err := range mediaErr {
		results[i].TweetID = items[i].Rendered.Tweet.ID
		if err == nil {
			continue
		}
		switch results[i].Status {
		case model.DeliveryAccepted:
			results[i].Status = model.DeliveryPartial
		case model.DeliverySkipped:
			results[i].Status = model.DeliveryFailed
		default:
			continue
		}
		results[i].Err = err
	}
	return results
}

func (caps SessionCaps) supports(kind model.MediaKind) bool {
	if kind == model.MediaVideo || kind == model.MediaDynamic {
		return caps.Video
	}
	return caps.Image
}

func pending(items []Item, err error) []Outcome {
	out := make([]Outcome, len(items))
	for i, it := range items {
		out[i] = Outcome{TweetID: it.Rendered.Tweet.ID, Status: model.DeliveryPending, Err: err}
	}
	return out
}

func (o Options) track(ctx context.Context, ids []string, sending bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.TrackAttempt != nil {
		return o.TrackAttempt(ids, sending)
	}
	return nil
}

func (s *Service) deliverForward(ctx context.Context, tr Transport, sid string, caps SessionCaps, items []Item, uploaded [][]UploadedMedia, opts Options) []Outcome {
	out := pending(items, nil)
	for start := 0; start < len(items); start += defaultForwardChunk {
		end := min(start+defaultForwardChunk, len(items))
		var nodes []message.ForwardItem
		var ids []string
		for i := start; i < end; i++ {
			chain := buildPlainMediaChain(items[i].Rendered, uploaded[i])
			if len(chain) == 0 {
				out[i].Status = model.DeliverySkipped
				continue
			}
			nodes = append(nodes, message.ForwardItem{Chain: chain})
			ids = append(ids, out[i].TweetID)
		}
		if len(nodes) == 0 {
			continue
		}
		if err := opts.track(ctx, ids, true); err != nil {
			copy(out[start:], pending(items[start:], err))
			break
		}
		res, err := tr.Send(ctx, sid, message.Forward(nodes...))
		status := classifySendResult(res, err)
		if status == model.DeliveryRejected {
			if err := opts.track(ctx, ids, false); err != nil {
				copy(out[start:], pending(items[start:], err))
				break
			}
			slog.WarnContext(ctx, fmt.Sprintf("%s合并转发被拒，当前 %d 条推文改为逐条发送", logtext.Prefix(ctx), len(ids)), "sid", sid, "count", len(ids))
			copy(out[start:end], s.deliverDirect(ctx, tr, sid, caps, items[start:end], uploaded[start:end], opts))
			for _, r := range out[start:end] {
				if r.Status == model.DeliveryPending {
					return out
				}
			}
			continue
		}
		for i := start; i < end; i++ {
			if out[i].Status != model.DeliverySkipped {
				out[i] = outcomeFromResult(out[i].TweetID, res, err)
			}
		}
		if status == model.DeliveryUnknown {
			break
		}
	}
	return out
}

func (s *Service) deliverDirect(ctx context.Context, tr Transport, sid string, caps SessionCaps, items []Item, uploaded [][]UploadedMedia, opts Options) []Outcome {
	out := pending(items, nil)
	for i, item := range items {
		if item.Rendered.SuppressText && len(uploaded[i]) == 0 {
			out[i].Status = model.DeliverySkipped
			continue
		}
		if i > 0 && opts.ItemInterval > 0 {
			select {
			case <-time.After(opts.ItemInterval):
			case <-ctx.Done():
			}
		}
		if err := opts.track(ctx, []string{out[i].TweetID}, true); err != nil {
			out[i].Err = err
			break
		}
		out[i] = s.deliverOneDirect(ctx, tr, sid, &caps, item.Rendered, uploaded[i])
	}
	return out
}

func (s *Service) deliverOneDirect(ctx context.Context, tr Transport, sid string, caps *SessionCaps, rendered render.RenderedTweet, mediaList []UploadedMedia) Outcome {
	tweetID := rendered.Tweet.ID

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
	limit := caps.TextLimit
	if limit <= 0 {
		limit = 4096
	}
	captionLimit := caps.CaptionLimit
	if captionLimit <= 0 {
		captionLimit = telegramCaptionUTF16
	}
	plain := rendered.PlainText
	sentText := !rendered.SuppressText && strings.TrimSpace(plain) != "" && (len(mediaList) == 0 || utf16Len(plain) > captionLimit)
	var lastOut Outcome
	if sentText {
		// 长文按纯文本切分，避免切断 Markdown 标记，降级也只发送当前段。
		if caps.Markdown && utf16Len(rendered.MarkdownText) <= limit && utf16Len(plain) <= limit {
			lastOut = s.sendTextOrMarkdown(ctx, tr, sid, caps, rendered.MarkdownText, plain)
			if lastOut.Status != model.DeliveryAccepted {
				return lastOut
			}
		} else {
			for _, chunk := range splitUTF16(plain, limit) {
				res, err := tr.Send(ctx, sid, message.Text(chunk))
				lastOut = combine(lastOut, outcomeFromResult(tweetID, res, err))
				if lastOut.Status != model.DeliveryAccepted {
					return lastOut
				}
			}
		}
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
		lastOut = combine(lastOut, outcomeFromResult(tweetID, res, err))
		if lastOut.Status != model.DeliveryAccepted {
			return lastOut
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
		lastOut = combine(lastOut, out)
		if lastOut.Status == model.DeliveryUnknown {
			return lastOut
		}
	}
	if !hasText && len(mediaList) == 0 {
		return Outcome{TweetID: tweetID, Status: model.DeliverySkipped}
	}
	return lastOut
}

// combine 合并同一条推文的物理回执，结果未知优先，后续成功不能覆盖已有失败。
func combine(prev, next Outcome) Outcome {
	if prev.Status == "" || next.Status == model.DeliveryUnknown {
		return next
	}
	if prev.Status == model.DeliveryUnknown {
		return prev
	}
	if prev.Status == next.Status {
		return next
	}
	if next.Status == model.DeliveryAccepted {
		prev, next = next, prev
	}
	if next.MessageRef == "" {
		next.MessageRef = prev.MessageRef
	}
	if next.Err == nil {
		next.Err = prev.Err
	}
	next.Status = model.DeliveryPartial
	return next
}

func (s *Service) sendTextOrMarkdown(ctx context.Context, tr Transport, sid string, caps *SessionCaps, mdText, plainText string) Outcome {
	if caps.Markdown {
		md := message.Markdown(mdText)
		res, err := tr.Send(ctx, sid, md)
		status := classifySendResult(res, err)
		if status != model.DeliveryRejected {
			return outcomeFromResult("", res, err)
		}
		// Markdown 被平台拒绝或报不支持/无权限时，立即退纯文本并记住该会话降级状态。
		code := errcode.Of(err)
		slog.InfoContext(ctx, logtext.Prefix(ctx)+"目标会话拒绝 Markdown，改用纯文本", "sid", sid, "code", code.String())
		caps.Markdown = false
		s.markdownFallback.Store(sid, true)
		fallback := plainText
		if strings.TrimSpace(fallback) == "" {
			fallback = md.PlainText().Text
		}
		res2, err2 := tr.Send(ctx, sid, message.Text(fallback))
		return outcomeFromResult("", res2, err2)
	}
	res, err := tr.Send(ctx, sid, message.Text(plainText))
	return outcomeFromResult("", res, err)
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
			accepted := false
			for _, p := range res.PartResults {
				if p.Status == message.PartAccepted {
					accepted = true
				}
				if p.Status == message.PartUnknown {
					return model.DeliveryUnknown
				}
			}
			if accepted {
				return model.DeliveryPartial
			}
			return model.DeliveryUnknown
		case message.SendUnknown:
			return model.DeliveryUnknown
		}
	}
	if err == nil {
		return model.DeliveryUnknown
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
