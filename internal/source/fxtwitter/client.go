// Package fxtwitter 实现 FxTwitter API v2 的博主时间线与单帖抓取。
package fxtwitter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
)

const (
	DefaultBaseURL   = "https://api.fxtwitter.com"
	maxResponseBytes = 5 << 20
)

// ErrNotFound 表示 Fx 返回 404，也可能是临时故障。
var ErrNotFound = errors.New("FxTwitter 返回 404，暂时无法确认账号或推文是否存在")

// TimelineOptions 控制单次博主时间线扫描行为。
type TimelineOptions struct {
	Count         int
	MaxPages      int
	FilterReposts bool
	SkipPlainText bool
	MediaFilter   model.MediaKind // 可选：只保留图片或视频
	StopAtIDs     map[string]struct{}
}

// Client 是无状态的 FxTwitter API 客户端。
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func (c *Client) baseURL() string {
	if strings.TrimSpace(c.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	}
	return DefaultBaseURL
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// FetchTimeline 拉取公开博主时间线。保留转推时严格走 /statuses，不误用 /media。
func (c *Client) FetchTimeline(ctx context.Context, username string, opts TimelineOptions) model.ScanResult {
	user := model.NormalizeUsername(username)
	res := model.ScanResult{
		SourceKey:     user,
		InstanceLabel: "fxtwitter",
	}
	if user == "" {
		res.Status = model.FetchFailed
		res.Err = errors.New("无效的用户名")
		return res
	}

	ctx, release, err := beginFetch(ctx)
	if err != nil {
		res.Status = model.FetchFailed
		res.Err = err
		return res
	}
	defer release()
	target := opts.Count
	if target <= 0 {
		target = 10
	}
	maxPages := opts.MaxPages
	if maxPages <= 0 {
		maxPages = 1
	}

	skipPlain := opts.SkipPlainText || opts.MediaFilter != ""
	// 转推守卫：仅当同时跳过纯文本且过滤转推时才允许使用 /media 专线。
	endpointPath := fmt.Sprintf("/2/profile/%s/statuses", url.PathEscape(user))
	if skipPlain && opts.FilterReposts {
		endpointPath = fmt.Sprintf("/2/profile/%s/media", url.PathEscape(user))
	}

	perPage := target
	if skipPlain || len(opts.StopAtIDs) > 0 {
		perPage = max(20, min(target*2, 100))
	}
	if perPage > 100 {
		perPage = 100
	}

	var (
		cursor       string
		seenInScan   = make(map[string]struct{})
		scannedIDs   []string
		topAnchorIDs []string
		matched      []model.Tweet
		rawTotal     int
		reachedStop  bool
		exhausted    bool
	)

	for page := 0; page < maxPages; page++ {
		q := url.Values{}
		q.Set("count", strconv.Itoa(perPage))
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		endpoint := c.baseURL() + endpointPath + "?" + q.Encode()
		payload, err := c.timelinePage(ctx, endpoint, user, page+1, &res.Attempts)
		if err != nil {
			res.Status = model.FetchFailed
			res.Err = err
			return res
		}
		items := extractResults(payload)
		if len(items) == 0 {
			exhausted = true
			break
		}
		before := len(scannedIDs)
		rawTotal += len(items)
		for _, item := range items {
			tw, ok := parseTweet(item, user)
			if !ok || tw.ID == "" {
				continue
			}
			if _, dup := seenInScan[tw.ID]; dup {
				continue
			}
			seenInScan[tw.ID] = struct{}{}
			scannedIDs = append(scannedIDs, tw.ID)
			if page == 0 && len(topAnchorIDs) < 20 {
				topAnchorIDs = append(topAnchorIDs, tw.ID)
			}
			if _, hit := opts.StopAtIDs[tw.ID]; hit {
				reachedStop = true
				break
			}
			if opts.FilterReposts && tw.IsRepost {
				continue
			}
			if skipPlain && tw.IsPlainText() {
				continue
			}
			if opts.MediaFilter != "" && !tw.HasMediaOfKind(opts.MediaFilter) {
				continue
			}
			matched = append(matched, tw)
		}
		if reachedStop {
			break
		}
		if len(opts.StopAtIDs) == 0 && len(matched) >= target {
			break
		}
		nextCursor := extractCursor(payload)
		if nextCursor != "" && (nextCursor == cursor || len(scannedIDs) == before) {
			break
		}
		if nextCursor == "" {
			exhausted = true
			break
		}
		cursor = nextCursor
	}

	res.ScannedIDs = scannedIDs
	res.TopAnchorIDs = model.NormalizeAnchorIDs(topAnchorIDs, 20)
	if len(opts.StopAtIDs) == 0 && len(matched) > target {
		matched = matched[:target]
	}
	res.Tweets = matched

	switch {
	case len(opts.StopAtIDs) > 0 && !reachedStop && !exhausted:
		res.Status = model.FetchIncomplete
		res.Complete = false
	case len(matched) > 0:
		res.Status = model.FetchSuccess
		res.Complete = true
	case rawTotal == 0:
		res.Status = model.FetchEmpty
		res.Complete = true
	default:
		res.Status = model.FetchFilteredEmpty
		res.Complete = true
	}
	return res
}

// ResolveStatus 解析单条公开推文。
func (c *Client) ResolveStatus(ctx context.Context, link model.StatusLink) (model.Tweet, error) {
	if !model.IsNumericID(link.StatusID) {
		return model.Tweet{}, errors.New("无效的推文 ID")
	}
	userSeg := link.Username
	if userSeg == "" {
		userSeg = "i"
	}
	endpoint := fmt.Sprintf("%s/%s/status/%s", c.baseURL(), url.PathEscape(userSeg), link.StatusID)
	ctx, release, err := beginFetch(ctx)
	if err != nil {
		return model.Tweet{}, err
	}
	defer release()
	if err := waitStart(ctx); err != nil {
		return model.Tweet{}, err
	}
	payload, _, err := c.fetchJSON(ctx, endpoint)
	if err != nil {
		return model.Tweet{}, err
	}
	tw, ok := parseTweet(payload, link.Username)
	if !ok {
		return model.Tweet{}, errors.New("fxtwitter: 响应缺少推文数据")
	}
	if tw.ID == "" {
		tw.ID = link.StatusID
	}
	if tw.URL == "" {
		tw.URL = link.CanonicalURL
	}
	return tw, nil
}

func (c *Client) fetchJSON(ctx context.Context, endpoint string) (map[string]any, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", network.DefaultUserAgent)
	req.Header.Set("Accept", "application/json,text/plain,*/*")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("fxtwitter 请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, resp.StatusCode, apiError(resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	body, err := network.ReadBodyLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return nil, 0, err
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, 0, fmt.Errorf("fxtwitter JSON 解析失败: %w", err)
	}
	if code, ok := asInt(data["code"]); ok && code >= 400 {
		return nil, code, apiError(code, resp.Header.Get("Retry-After"))
	}
	return data, resp.StatusCode, nil
}

func extractResults(data map[string]any) []map[string]any {
	for _, key := range []string{"results", "tweets", "statuses"} {
		if arr, ok := data[key].([]any); ok {
			out := make([]map[string]any, 0, len(arr))
			for _, item := range arr {
				if m, ok := item.(map[string]any); ok {
					out = append(out, m)
				}
			}
			return out
		}
	}
	return nil
}

func extractCursor(data map[string]any) string {
	switch v := data["cursor"].(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		return strings.TrimSpace(asString(v["bottom"]))
	default:
		return ""
	}
}

func parseTweet(raw map[string]any, fallbackUser string) (model.Tweet, bool) {
	twMap := raw
	if nested, ok := raw["tweet"].(map[string]any); ok {
		twMap = nested
	}
	if twMap == nil {
		return model.Tweet{}, false
	}

	authorMap, _ := twMap["author"].(map[string]any)
	handle := model.NormalizeUsername(firstNonEmpty(
		asString(authorMap["screen_name"]),
		asString(authorMap["username"]),
		fallbackUser,
	))
	authorName := strings.TrimSpace(asString(authorMap["name"]))
	if authorName == "" {
		authorName = handle
	}
	statusID := strings.TrimSpace(firstNonEmpty(asString(twMap["id"]), asString(twMap["id_str"])))
	statusURL := strings.TrimSpace(asString(twMap["url"]))
	if statusID == "" && statusURL != "" {
		if parsed, ok := model.ParseStatusLink(statusURL); ok {
			statusID = parsed.StatusID
			if handle == "" {
				handle = parsed.Username
			}
		}
	}
	if statusURL == "" && statusID != "" {
		statusURL = model.CanonicalStatusURL(handle, statusID)
	}

	text := extractText(twMap)
	mediaItems := extractMedia(twMap)
	quote := extractQuote(twMap)
	if text == "" && len(mediaItems) == 0 && quote == nil {
		return model.Tweet{}, false
	}

	repostedBy := extractAuthorHandle(twMap["reposted_by"])
	isRepost := repostedBy != "" || truthy(twMap["retweeted_status"]) || truthy(twMap["is_retweet"]) || truthy(twMap["retweet"])
	sensitive, _ := twMap["possibly_sensitive"].(bool)
	publishedAt := parsePublished(twMap)

	sourceUser := model.NormalizeUsername(fallbackUser)
	if sourceUser == "" {
		sourceUser = handle
	}

	return model.Tweet{
		ID:             statusID,
		Username:       sourceUser,
		AuthorName:     authorName,
		AuthorHandle:   handle,
		Text:           text,
		URL:            statusURL,
		PublishedAt:    publishedAt,
		IsRepost:       isRepost,
		RepostedBy:     repostedBy,
		Sensitive:      sensitive,
		HasAuthorMedia: len(mediaItems) > 0,
		Media:          mediaItems,
		Quote:          quote,
	}, true
}

func extractText(m map[string]any) string {
	if v, exists := m["text"]; exists {
		switch t := v.(type) {
		case string:
			return strings.TrimSpace(t)
		case map[string]any:
			return textFromRawObj(t)
		}
	}
	if raw, ok := m["raw_text"].(map[string]any); ok {
		return textFromRawObj(raw)
	}
	return strings.TrimSpace(asString(m["raw_text"]))
}

func textFromRawObj(obj map[string]any) string {
	text := asString(obj["text"])
	if text == "" {
		return ""
	}
	if rng, ok := obj["display_text_range"].([]any); ok && len(rng) >= 2 {
		start, ok1 := asInt(rng[0])
		end, ok2 := asInt(rng[1])
		if ok1 && ok2 {
			if end <= start {
				return ""
			}
			runes := []rune(text)
			if start >= 0 && end <= len(runes) {
				if sliced := strings.TrimSpace(string(runes[start:end])); sliced != "" {
					return sliced
				}
			}
		}
	}
	return strings.TrimSpace(text)
}

func extractQuote(m map[string]any) *model.Quote {
	qMap, ok := m["quote"].(map[string]any)
	if !ok {
		return nil
	}
	authorMap, _ := qMap["author"].(map[string]any)
	handle := model.NormalizeUsername(firstNonEmpty(asString(authorMap["screen_name"]), asString(authorMap["username"])))
	name := strings.TrimSpace(asString(authorMap["name"]))
	text := extractText(qMap)
	qURL := strings.TrimSpace(asString(qMap["url"]))
	if qURL == "" {
		if qid := strings.TrimSpace(firstNonEmpty(asString(qMap["id"]), asString(qMap["id_str"]))); qid != "" {
			qURL = model.CanonicalStatusURL(handle, qid)
		}
	}
	if handle == "" && text == "" && qURL == "" {
		return nil
	}
	sensitive, _ := qMap["possibly_sensitive"].(bool)
	return &model.Quote{
		AuthorName:     name,
		AuthorUsername: handle,
		Text:           text,
		URL:            qURL,
		Sensitive:      sensitive,
		Media:          extractMedia(qMap),
	}
}

func extractMedia(m map[string]any) []model.MediaItem {
	mediaBlock, ok := m["media"].(map[string]any)
	if !ok {
		return nil
	}
	rawList, ok := mediaBlock["all"].([]any)
	if !ok {
		// 兼容只有 photos / videos 分开字段的旧格式。
		if photos, ok := mediaBlock["photos"].([]any); ok {
			rawList = append(rawList, photos...)
		}
		if videos, ok := mediaBlock["videos"].([]any); ok {
			rawList = append(rawList, videos...)
		}
	}
	if len(rawList) == 0 {
		return nil
	}

	topDur := extractDuration(m)
	seen := make(map[string]struct{}, len(rawList))
	out := make([]model.MediaItem, 0, len(rawList))
	for _, elem := range rawList {
		item, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		kind := normalizeMediaKind(asString(item["type"]))
		dur := extractDuration(item)
		if dur <= 0 {
			dur = topDur
		}
		thumb := strings.TrimSpace(asString(item["thumbnail_url"]))
		variants := extractVariants(item)
		primary := strings.TrimSpace(firstNonEmpty(asString(item["url"]), thumb))
		if kind == model.MediaVideo || kind == model.MediaDynamic {
			if best := bestVariantURL(variants); best != "" {
				primary = best
			}
		}
		if !strings.HasPrefix(primary, "http://") && !strings.HasPrefix(primary, "https://") {
			continue
		}
		if _, dup := seen[primary]; dup {
			continue
		}
		seen[primary] = struct{}{}
		out = append(out, model.MediaItem{
			Kind:            kind,
			URL:             primary,
			ThumbnailURL:    thumb,
			DurationSeconds: dur,
			Variants:        variants,
		})
	}
	return out
}

func extractVariants(item map[string]any) []model.MediaVariant {
	var rawList []any
	for _, key := range []string{"variants", "formats"} {
		if list, ok := item[key].([]any); ok && len(list) > 0 {
			rawList = list
			break
		}
	}
	if len(rawList) == 0 {
		if vi, ok := item["video_info"].(map[string]any); ok {
			if list, ok := vi["variants"].([]any); ok {
				rawList = list
			}
		}
	}
	if len(rawList) == 0 {
		return nil
	}
	out := make([]model.MediaVariant, 0, len(rawList))
	for _, elem := range rawList {
		vm, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		vurl := strings.TrimSpace(firstNonEmpty(asString(vm["url"]), asString(vm["src"])))
		if vurl == "" {
			continue
		}
		ct := strings.ToLower(strings.TrimSpace(asString(vm["content_type"])))
		if strings.Contains(ct, "mpegurl") || strings.Contains(strings.ToLower(vurl), ".m3u8") {
			continue
		}
		br, _ := asInt64(vm["bitrate"])
		w, _ := asInt(vm["width"])
		h, _ := asInt(vm["height"])
		out = append(out, model.MediaVariant{
			URL:         vurl,
			Bitrate:     br,
			Width:       w,
			Height:      h,
			ContentType: ct,
		})
	}
	return out
}

func bestVariantURL(variants []model.MediaVariant) string {
	var best string
	var maxBR int64 = -1
	for _, v := range variants {
		if v.Bitrate >= maxBR {
			maxBR = v.Bitrate
			best = v.URL
		}
	}
	return best
}

func extractDuration(m map[string]any) float64 {
	if v, ok := asFloat(m["duration"]); ok && v > 0 {
		return v
	}
	if v, ok := asFloat(m["duration_seconds"]); ok && v > 0 {
		return v
	}
	if v, ok := asFloat(m["duration_millis"]); ok && v > 0 {
		return v / 1000.0
	}
	if vi, ok := m["video_info"].(map[string]any); ok {
		if v, ok := asFloat(vi["duration_millis"]); ok && v > 0 {
			return v / 1000.0
		}
	}
	return 0
}

func normalizeMediaKind(raw string) model.MediaKind {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "gif", "animated_gif", "dynamic":
		return model.MediaDynamic
	case "video":
		return model.MediaVideo
	default:
		return model.MediaImage
	}
}

func extractAuthorHandle(v any) string {
	switch x := v.(type) {
	case string:
		return model.NormalizeUsername(x)
	case map[string]any:
		return model.NormalizeUsername(firstNonEmpty(asString(x["screen_name"]), asString(x["username"])))
	default:
		return ""
	}
}

func parsePublished(m map[string]any) time.Time {
	if raw := strings.TrimSpace(asString(m["created_at"])); raw != "" {
		for _, layout := range []string{time.RubyDate, time.RFC1123Z, time.RFC1123, time.RFC3339} {
			if t, err := time.Parse(layout, raw); err == nil {
				utc := t.UTC()
				return utc
			}
		}
	}
	if ts, ok := asFloat(m["created_timestamp"]); ok && ts > 0 {
		utc := time.Unix(int64(ts), 0).UTC()
		return utc
	}
	return time.Time{}
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return ""
	}
}

func asInt(v any) (int, bool) {
	i, ok := asInt64(v)
	return int(i), ok
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case json.Number:
		i, err := x.Int64()
		return i, err == nil
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return i, err == nil
	default:
		return 0, false
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return strings.TrimSpace(x) != ""
	case map[string]any:
		return len(x) > 0
	default:
		return true
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
