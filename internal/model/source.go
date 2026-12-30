package model

import (
	"net/url"
	"slices"
	"strings"
)

// GroupType 表示订阅分组类型（当前支持博主与公开 List）。
type GroupType string

const (
	GroupBlogger GroupType = "blogger"
	GroupList    GroupType = "list"
)

// MediaMode 控制推送内容展示形式。
type MediaMode string

const (
	MediaModeFull   MediaMode = "full"         // 完整推文
	MediaModeAuthor MediaMode = "media_author" // 仅媒体（保留作者）
	MediaModeOnly   MediaMode = "media_only"   // 仅媒体（不含文字）
)

// FetchStatus 描述单个来源一次抓取扫描的完整度与分类结果。
type FetchStatus string

const (
	FetchSuccess       FetchStatus = "success"        // 正常拿到候选推文
	FetchEmpty         FetchStatus = "empty"          // 来源确实无内容
	FetchFilteredEmpty FetchStatus = "filtered_empty" // 原始页有条目，但全被过滤
	FetchIncomplete    FetchStatus = "incomplete"     // 翻页未触达上轮水位边界
	FetchFailed        FetchStatus = "failed"         // 抓取失败
)

// DeliveryStatus 描述一次发送或单目标投递的状态。
type DeliveryStatus string

const (
	DeliveryPending  DeliveryStatus = "pending"
	DeliveryAccepted DeliveryStatus = "accepted"
	DeliveryRejected DeliveryStatus = "rejected"
	DeliveryPartial  DeliveryStatus = "partial"
	DeliveryUnknown  DeliveryStatus = "unknown"
	DeliverySkipped  DeliveryStatus = "skipped"
	DeliveryFailed   DeliveryStatus = "failed"
)

// Terminal 只有已处理的结果才允许推进分组进度。平台结果未知时禁止自动重发。
func (d DeliveryStatus) Terminal() bool {
	switch d {
	case DeliveryAccepted, DeliveryRejected, DeliveryUnknown, DeliveryPartial, DeliverySkipped, DeliveryFailed:
		return true
	}
	return false
}

// ScanResult 统一表示单个来源（博主或 List）的抓取结果。
type ScanResult struct {
	SourceKey     string
	Tweets        []Tweet
	ScannedIDs    []string // 本次扫描实际见到的全部状态 ID（含被过滤条目）
	TopAnchorIDs  []string // 本次首屏锚点 ID（最多 20 个，按新到旧）
	Status        FetchStatus
	Complete      bool
	InstanceLabel string
	Attempts      []string
	Err           error
}

var reservedProfilePaths = map[string]struct{}{
	"i":             {},
	"home":          {},
	"explore":       {},
	"search":        {},
	"settings":      {},
	"messages":      {},
	"notifications": {},
	"intent":        {},
	"compose":       {},
	"hashtag":       {},
	"share":         {},
	"login":         {},
	"signup":        {},
	"tos":           {},
	"privacy":       {},
}

// NormalizeUsername 规范化 X/Twitter 用户名（支持 @handle 或直接粘贴 x.com / twitter.com 主页链接）。
func NormalizeUsername(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if extracted, isURL := extractUsernameFromURL(s); isURL {
		s = extracted
	}
	s = strings.TrimPrefix(s, "@")
	s = strings.Trim(s, "/")
	if s == "" {
		return ""
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return ""
	}
	lower := strings.ToLower(s)
	if _, reserved := reservedProfilePaths[lower]; reserved {
		return ""
	}
	return lower
}

func extractUsernameFromURL(raw string) (string, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), ".,;:!?。，、！？；：）)】》」』\"'")
	candidate := trimmed
	lower := strings.ToLower(candidate)
	hasScheme := strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
	if !hasScheme {
		// 兼容不带协议头的 x.com/nasa 或 twitter.com/nasa
		if !strings.Contains(candidate, "/") {
			return "", false
		}
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return "", hasScheme
	}
	host := strings.ToLower(u.Hostname())
	if _, ok := allowedStatusHosts[host]; !ok {
		return "", hasScheme
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return "", true
	}
	first := strings.TrimPrefix(strings.TrimSpace(segs[0]), "@")
	if _, reserved := reservedProfilePaths[strings.ToLower(first)]; reserved {
		return "", true
	}
	return first, true
}

// NormalizeListID 规范化纯数字公开 List ID（支持直接粘贴 /i/lists/<id> 链接）。
func NormalizeListID(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(strings.ToLower(s), "/i/lists/"); idx >= 0 {
		s = s[idx+len("/i/lists/"):]
		if cut := strings.IndexAny(s, "/?#"); cut >= 0 {
			s = s[:cut]
		}
	}
	s = strings.TrimPrefix(strings.ToLower(s), "list:")
	s = strings.TrimSpace(s)
	if !IsNumericID(s) {
		return ""
	}
	return s
}

// BloggerSourceKey 返回博主来源的存储键。
func BloggerSourceKey(username string) string {
	return NormalizeUsername(username)
}

// ListSourceKey 返回公开 List 来源的存储键。
func ListSourceKey(listID string) string {
	id := NormalizeListID(listID)
	if id == "" {
		return ""
	}
	return "list:" + id
}

// FormatSourceLabel 返回适合向用户展示的来源名称。
func FormatSourceLabel(sourceKey string) string {
	if id, ok := strings.CutPrefix(sourceKey, "list:"); ok {
		return "List#" + id
	}
	if sourceKey == "" {
		return ""
	}
	return "@" + sourceKey
}

// IsNumericID 判断字符串是否为非空纯十进制数字（推文 ID / List ID）。
func IsNumericID(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// CompareStatusID 按无符号十进制数值大小比较两个推文 ID（a < b 返回 -1，相等返回 0，a > b 返回 1）。
func CompareStatusID(a, b string) int {
	a = strings.TrimLeft(strings.TrimSpace(a), "0")
	b = strings.TrimLeft(strings.TrimSpace(b), "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// NormalizeAnchorIDs 清洗并去重首屏锚点 ID，保留前 limit 个合法数字 ID。
func NormalizeAnchorIDs(ids []string, limit int) []string {
	if limit <= 0 {
		limit = 20
	}
	seen := make(map[string]struct{}, min(len(ids), limit))
	out := make([]string, 0, min(len(ids), limit))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if !IsNumericID(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// SortTweetsNewestFirst 按状态 ID 从新到旧稳定排序。
func SortTweetsNewestFirst(tweets []Tweet) {
	slices.SortStableFunc(tweets, func(a, b Tweet) int {
		return CompareStatusID(b.ID, a.ID)
	})
}
