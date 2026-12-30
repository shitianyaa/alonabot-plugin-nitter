// Package model 定义推文、媒体、分组与状态机的纯领域类型（零 SDK 依赖）。
package model

import (
	"slices"
	"strings"
	"time"
)

// MediaKind 标识推文附件类型。
type MediaKind string

const (
	MediaImage   MediaKind = "image"
	MediaVideo   MediaKind = "video"
	MediaDynamic MediaKind = "dynamic" // GIF / 循环动图
)

// MediaVariant 描述视频的单个清晰度变体。
type MediaVariant struct {
	URL         string `json:"url"`
	Bitrate     int64  `json:"bitrate,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	ContentType string `json:"content_type,omitempty"`
}

// MediaItem 表示一条推文附带的单个媒体资源。
type MediaItem struct {
	Kind            MediaKind      `json:"kind"`
	URL             string         `json:"url"`
	FallbackURL     string         `json:"fallback_url,omitempty"`
	ThumbnailURL    string         `json:"thumbnail_url,omitempty"`
	DurationSeconds float64        `json:"duration_seconds,omitempty"`
	Variants        []MediaVariant `json:"variants,omitempty"`
	FromInstance    bool           `json:"from_instance,omitempty"`
}

// Quote 表示被引用推文的精简内容。
type Quote struct {
	AuthorName     string      `json:"author_name,omitempty"`
	AuthorUsername string      `json:"author_username,omitempty"`
	Text           string      `json:"text,omitempty"`
	TranslatedText string      `json:"translated_text,omitempty"`
	URL            string      `json:"url,omitempty"`
	Sensitive      bool        `json:"sensitive,omitempty"`
	Media          []MediaItem `json:"media,omitempty"`
}

// Tweet 表示标准化后的公开推文模型。
type Tweet struct {
	ID             string      `json:"id"`
	Username       string      `json:"username"`                   // 来源或作者用户名（小写规范化）
	AuthorName     string      `json:"author_name,omitempty"`      // 展示昵称
	AuthorHandle   string      `json:"author_handle,omitempty"`    // 实际发帖作者 handle（小写）
	Text           string      `json:"text,omitempty"`             // 清洗后的正文
	TranslatedText string      `json:"translated_text,omitempty"`  // 译文（未翻译为空）
	URL            string      `json:"url,omitempty"`              // 规范 x.com 链接
	PublishedAt    time.Time   `json:"published_at,omitempty"`     // 发布时间（UTC）
	PublishedText  string      `json:"published_text,omitempty"`   // 展示用时间文本
	IsRepost       bool        `json:"is_repost,omitempty"`        // 纯转推标记
	RepostedBy     string      `json:"reposted_by,omitempty"`      // 转推者 handle
	Sensitive      bool        `json:"sensitive,omitempty"`        // 明确敏感标记（仅 FxTwitter 等来源携带）
	HasAuthorMedia bool        `json:"has_author_media,omitempty"` // 作者自身是否附带图片/视频/GIF
	Media          []MediaItem `json:"media,omitempty"`            // 作者媒体列表
	Quote          *Quote      `json:"quote,omitempty"`            // 可选引用推文
}

// EffectiveAuthor 返回用于黑名单匹配与归属判定的实际作者 handle（小写）。
func (t Tweet) EffectiveAuthor() string {
	if h := NormalizeUsername(t.AuthorHandle); h != "" {
		return h
	}
	return NormalizeUsername(t.Username)
}

// HasMedia 判断作者是否包含图片、视频或 GIF（不含引用媒体的纯转述不算）。
func (t Tweet) HasMedia() bool {
	return t.HasAuthorMedia || len(t.Media) > 0
}

// IsPlainText 判断该推文是否为无作者媒体的纯文本推文。
func (t Tweet) IsPlainText() bool {
	return !t.HasMedia()
}

// HasMediaOfKind 判断推文是否包含指定种类的媒体（video 同时涵盖 dynamic/GIF）。
func (t Tweet) HasMediaOfKind(kind MediaKind) bool {
	for _, m := range t.Media {
		switch kind {
		case MediaImage:
			if m.Kind == MediaImage {
				return true
			}
		case MediaVideo:
			if m.Kind == MediaVideo || m.Kind == MediaDynamic {
				return true
			}
		default:
			if m.Kind == kind {
				return true
			}
		}
	}
	return false
}

// Clone 返回推文的深拷贝，避免并发渲染或翻译互相覆盖字段。
func (t Tweet) Clone() Tweet {
	out := t
	if len(t.Media) > 0 {
		out.Media = make([]MediaItem, len(t.Media))
		for i, m := range t.Media {
			mc := m
			if len(m.Variants) > 0 {
				mc.Variants = slices.Clone(m.Variants)
			}
			out.Media[i] = mc
		}
	}
	if t.Quote != nil {
		q := *t.Quote
		if len(t.Quote.Media) > 0 {
			q.Media = slices.Clone(t.Quote.Media)
		}
		out.Quote = &q
	}
	return out
}

// CanonicalStatusURL 生成规范的 x.com 状态链接。
func CanonicalStatusURL(username, statusID string) string {
	id := strings.TrimSpace(statusID)
	if id == "" {
		return ""
	}
	user := NormalizeUsername(username)
	if user == "" {
		return "https://x.com/i/status/" + id
	}
	return "https://x.com/" + user + "/status/" + id
}
