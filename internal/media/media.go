// Package media 负责推文媒体候选筛选、画质/大小降档、xdown 视频补源与单次临时文件下载。
package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	xhtml "golang.org/x/net/html"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
)

const defaultXdownURL = "https://xdown.app/api/ajaxSearch"

// Downloaded 描述已落盘的单次临时媒体文件，由调用方在投递结束后统一清理。
type Downloaded struct {
	Kind  model.MediaKind
	Path  string
	MIME  string
	Bytes int64
}

// PrepareOptions 控制单次推文媒体下载策略。
type PrepareOptions struct {
	SendImages       bool
	SendVideos       bool
	Quality          string  // "high" | "medium" | "low"
	MaxDurationSec   float64 // 0 表示不限
	MaxSizeBytes     int64   // 0 表示默认 25MB
	MaxMediaPerTweet int     // 0 表示不限
	TempDir          string
}

// Downloader 从上游或自建实例流式下载媒体到临时目录，不维护持久缓存目录。
type Downloader struct {
	MediaHTTP    *http.Client
	NitterHTTP   *http.Client
	XdownBaseURL string
	AllowPrivate bool // 仅单元测试或受控环境设为 true
}

// PrepareTweet 下载推文所需媒体；返回的 cleanup 函数必须被调用以删除本次临时文件。
func (d *Downloader) PrepareTweet(ctx context.Context, tweet model.Tweet, opts PrepareOptions) ([]Downloaded, func(), error) {
	var files []Downloaded
	cleanup := func() {
		for _, f := range files {
			if f.Path != "" {
				_ = os.Remove(f.Path)
			}
		}
	}
	if !opts.SendImages && !opts.SendVideos {
		return nil, cleanup, nil
	}

	items := selectCandidates(tweet.Media, opts)
	// 当 Nitter/Shitter 仅抓到视频缩略图且允许发视频时，尝试用 xdown 补齐直链。
	if opts.SendVideos && needsXdownVideoEnrichment(items) && tweet.URL != "" {
		if enriched := d.fetchXdownCandidates(ctx, tweet.URL); len(enriched) > 0 {
			items = selectCandidates(enriched, opts)
		}
	}
	if len(items) == 0 {
		return nil, cleanup, nil
	}
	if opts.MaxMediaPerTweet > 0 && len(items) > opts.MaxMediaPerTweet {
		items = items[:opts.MaxMediaPerTweet]
	}

	maxSize := opts.MaxSizeBytes
	if maxSize <= 0 {
		maxSize = 25 << 20
	}

	var firstErr error
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		if (item.Kind == model.MediaVideo || item.Kind == model.MediaDynamic) && opts.MaxDurationSec > 0 && item.DurationSeconds > opts.MaxDurationSec {
			continue
		}
		urls := orderedDownloadURLs(item, opts.Quality)
		var got *Downloaded
		for _, candidateURL := range urls {
			fromInstance := item.FromInstance && candidateURL == item.URL
			dl, err := d.downloadOne(ctx, candidateURL, item.Kind, fromInstance, maxSize, opts.TempDir)
			if err == nil {
				got = &dl
				break
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		if got != nil {
			files = append(files, *got)
		}
	}

	if len(files) == 0 && firstErr != nil {
		return nil, cleanup, firstErr
	}
	return files, cleanup, nil
}

func selectCandidates(items []model.MediaItem, opts PrepareOptions) []model.MediaItem {
	if len(items) == 0 {
		return nil
	}
	// 同一推文同时存在视频与对应封面时，视频优先，避免把视频封面重复当图片发出。
	thumbSet := make(map[string]struct{})
	for _, item := range items {
		if (item.Kind == model.MediaVideo || item.Kind == model.MediaDynamic) && item.ThumbnailURL != "" {
			thumbSet[item.ThumbnailURL] = struct{}{}
		}
	}
	var out []model.MediaItem
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item.URL == "" {
			continue
		}
		if item.Kind == model.MediaImage {
			if !opts.SendImages {
				continue
			}
			if _, isVideoCover := thumbSet[item.URL]; isVideoCover && opts.SendVideos {
				continue
			}
		} else {
			if !opts.SendVideos {
				continue
			}
		}
		if _, dup := seen[item.URL]; dup {
			continue
		}
		seen[item.URL] = struct{}{}
		out = append(out, item)
	}
	return out
}

func needsXdownVideoEnrichment(items []model.MediaItem) bool {
	for _, item := range items {
		if (item.Kind == model.MediaVideo || item.Kind == model.MediaDynamic) && len(item.Variants) == 0 {
			lower := strings.ToLower(item.URL)
			if !strings.Contains(lower, ".mp4") && !strings.Contains(lower, "video.twimg.com") {
				return true
			}
		}
	}
	return false
}

func orderedDownloadURLs(item model.MediaItem, quality string) []string {
	var out []string
	appendUnique := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || slices.Contains(out, u) {
			return
		}
		out = append(out, u)
	}

	if item.Kind == model.MediaImage {
		appendUnique(preferPBSQuality(item.URL, quality))
		appendUnique(item.URL)
		appendUnique(preferPBSQuality(item.FallbackURL, quality))
		appendUnique(item.FallbackURL)
		return out
	}

	// 视频/GIF 按画质档位排序变体，下载超限时自动降档尝试更低码率。
	if len(item.Variants) > 0 {
		sorted := slices.Clone(item.Variants)
		slices.SortFunc(sorted, func(a, b model.MediaVariant) int {
			switch quality {
			case "low":
				if a.Bitrate != b.Bitrate {
					if a.Bitrate < b.Bitrate {
						return -1
					}
					return 1
				}
			default:
				if a.Bitrate != b.Bitrate {
					if a.Bitrate > b.Bitrate {
						return -1
					}
					return 1
				}
			}
			return 0
		})
		if quality == "medium" && len(sorted) >= 3 {
			mid := len(sorted) / 2
			appendUnique(sorted[mid].URL)
		}
		for _, v := range sorted {
			appendUnique(v.URL)
		}
	}
	appendUnique(item.URL)
	appendUnique(item.FallbackURL)
	return out
}

// preferPBSQuality 按画质档位调整 pbs.twimg.com 图片尺寸参数。
func preferPBSQuality(rawURL, quality string) string {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Hostname(), "pbs.twimg.com") {
		return rawURL
	}
	q := u.Query()
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "low":
		q.Set("name", "small")
	case "medium":
		q.Set("name", "medium")
	default:
		q.Set("name", "orig")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (d *Downloader) downloadOne(ctx context.Context, rawURL string, kind model.MediaKind, fromInstance bool, maxSize int64, tempDir string) (Downloaded, error) {
	allowPriv := d.AllowPrivate || fromInstance
	if _, err := network.ValidateHTTPURL(rawURL, allowPriv); err != nil {
		return Downloaded{}, err
	}
	client := d.MediaHTTP
	if fromInstance && d.NitterHTTP != nil {
		client = d.NitterHTTP
	}
	if client == nil {
		client = http.DefaultClient
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Downloaded{}, err
	}
	req.Header.Set("User-Agent", network.DefaultUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return Downloaded{}, fmt.Errorf("媒体下载失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return Downloaded{}, fmt.Errorf("媒体 HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxSize {
		return Downloaded{}, fmt.Errorf("媒体超过大小限制 (%d > %d)", resp.ContentLength, maxSize)
	}

	if tempDir != "" {
		_ = os.MkdirAll(tempDir, 0o700)
	}
	f, err := os.CreateTemp(tempDir, "nitter-media-*"+extForKind(kind))
	if err != nil {
		return Downloaded{}, err
	}
	path := f.Name()
	success := false
	defer func() {
		_ = f.Close()
		if !success {
			_ = os.Remove(path)
		}
	}()

	// 先读前 512 字节探测真实 MIME，避免把错误 HTML 页当成图片/视频发送。
	head := make([]byte, 512)
	n, readErr := io.ReadFull(resp.Body, head)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return Downloaded{}, readErr
	}
	head = head[:n]
	if len(head) == 0 {
		return Downloaded{}, errors.New("媒体内容为空")
	}
	detected := strings.ToLower(http.DetectContentType(head))
	if strings.HasPrefix(detected, "text/html") || strings.HasPrefix(detected, "text/plain") {
		return Downloaded{}, fmt.Errorf("媒体响应不是二进制资源 (%s)", detected)
	}

	if _, err := f.Write(head); err != nil {
		return Downloaded{}, err
	}
	copied, err := io.Copy(f, io.LimitReader(resp.Body, maxSize-int64(len(head))+1))
	if err != nil {
		return Downloaded{}, err
	}
	total := int64(len(head)) + copied
	if total > maxSize {
		return Downloaded{}, fmt.Errorf("媒体超过大小限制 (%d > %d)", total, maxSize)
	}

	mimeType := normalizeMIME(detected, resp.Header.Get("Content-Type"), kind)
	success = true
	return Downloaded{
		Kind:  kind,
		Path:  path,
		MIME:  mimeType,
		Bytes: total,
	}, nil
}

func (d *Downloader) fetchXdownCandidates(ctx context.Context, statusURL string) []model.MediaItem {
	endpoint := strings.TrimSpace(d.XdownBaseURL)
	if endpoint == "" {
		endpoint = defaultXdownURL
	}
	client := d.MediaHTTP
	if client == nil {
		client = http.DefaultClient
	}
	form := url.Values{}
	form.Set("q", statusURL)
	form.Set("lang", "zh-cn")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", network.DefaultUserAgent)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil || resp.StatusCode >= 400 {
		if resp != nil {
			resp.Body.Close()
		}
		return nil
	}
	defer resp.Body.Close()
	body, err := network.ReadBodyLimited(resp.Body, 1<<20)
	if err != nil {
		return nil
	}
	return parseXdownHTML(string(body))
}

func parseXdownHTML(htmlText string) []model.MediaItem {
	doc, err := xhtml.Parse(strings.NewReader(htmlText))
	if err != nil {
		return nil
	}
	var variants []model.MediaVariant
	var out []model.MediaItem
	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, "a") {
			var href, cls string
			for _, a := range n.Attr {
				if strings.EqualFold(a.Key, "href") {
					href = strings.TrimSpace(a.Val)
				}
				if strings.EqualFold(a.Key, "class") {
					cls = strings.ToLower(a.Val)
				}
			}
			if href != "" && (strings.Contains(cls, "tw-button-dl") || strings.Contains(cls, "abutton")) {
				lowerHref := strings.ToLower(href)
				if strings.Contains(lowerHref, ".mp4") || strings.Contains(lowerHref, "video") {
					variants = append(variants, model.MediaVariant{URL: href, ContentType: "video/mp4"})
				} else if strings.Contains(lowerHref, ".jpg") || strings.Contains(lowerHref, ".png") || strings.Contains(lowerHref, ".webp") {
					out = append(out, model.MediaItem{Kind: model.MediaImage, URL: href})
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if len(variants) > 0 {
		out = append([]model.MediaItem{{
			Kind:     model.MediaVideo,
			URL:      variants[0].URL,
			Variants: variants,
		}}, out...)
	}
	return out
}

func extForKind(kind model.MediaKind) string {
	if kind == model.MediaVideo || kind == model.MediaDynamic {
		return ".mp4"
	}
	return ".jpg"
}

func normalizeMIME(detected, headerCT string, kind model.MediaKind) string {
	if strings.HasPrefix(detected, "image/") || strings.HasPrefix(detected, "video/") {
		return strings.Split(detected, ";")[0]
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(headerCT, ";")[0]))
	if strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "video/") {
		return ct
	}
	if kind == model.MediaVideo || kind == model.MediaDynamic {
		return "video/mp4"
	}
	return "image/jpeg"
}
