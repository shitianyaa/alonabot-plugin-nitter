// Package vxtwitter 实现 VxTwitter 单帖状态解析（作为链接自动预览的双源回退）。
package vxtwitter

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
	DefaultBaseURL   = "https://api.vxtwitter.com"
	maxResponseBytes = 2 << 20
)

// Client 是无状态的 VxTwitter 单帖解析客户端。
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

// ResolveStatus 通过 VxTwitter API 解析单条推文，含正文、媒体和引用推文。
func (c *Client) ResolveStatus(ctx context.Context, link model.StatusLink) (model.Tweet, error) {
	if !model.IsNumericID(link.StatusID) {
		return model.Tweet{}, errors.New("无效的推文 ID")
	}
	userSeg := link.Username
	if userSeg == "" {
		userSeg = "Twitter"
	}
	endpoint := fmt.Sprintf("%s/%s/status/%s", c.baseURL(), url.PathEscape(userSeg), link.StatusID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return model.Tweet{}, err
	}
	req.Header.Set("User-Agent", network.DefaultUserAgent)
	req.Header.Set("Accept", "application/json,text/plain,*/*")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return model.Tweet{}, fmt.Errorf("vxtwitter 请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return model.Tweet{}, fmt.Errorf("vxtwitter HTTP %d", resp.StatusCode)
	}
	body, err := network.ReadBodyLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return model.Tweet{}, err
	}

	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return model.Tweet{}, fmt.Errorf("vxtwitter JSON 解析失败: %w", err)
	}
	return parseStatus(data, link)
}

func parseStatus(data map[string]any, link model.StatusLink) (model.Tweet, error) {
	handle := model.NormalizeUsername(strVal(data["user_screen_name"]))
	if handle == "" {
		handle = link.Username
	}
	authorName := strings.TrimSpace(strVal(data["user_name"]))
	if authorName == "" {
		authorName = handle
	}
	id := strings.TrimSpace(strVal(data["tweetID"]))
	if id == "" {
		id = link.StatusID
	}
	tweetURL := strings.TrimSpace(strVal(data["tweetURL"]))
	if tweetURL == "" {
		tweetURL = model.CanonicalStatusURL(handle, id)
	}
	text := strings.TrimSpace(strVal(data["text"]))
	mediaItems := parseMedia(data)
	quote := parseQuote(data)
	if text == "" && len(mediaItems) == 0 && quote == nil {
		return model.Tweet{}, errors.New("vxtwitter: 响应缺少有效内容")
	}
	sensitive, _ := data["possibly_sensitive"].(bool)
	publishedAt, publishedText := parseTime(data)

	return model.Tweet{
		ID:             id,
		Username:       handle,
		AuthorName:     authorName,
		AuthorHandle:   handle,
		Text:           text,
		URL:            tweetURL,
		PublishedAt:    publishedAt,
		PublishedText:  publishedText,
		Sensitive:      sensitive,
		HasAuthorMedia: len(mediaItems) > 0,
		Media:          mediaItems,
		Quote:          quote,
	}, nil
}

func parseMedia(data map[string]any) []model.MediaItem {
	var out []model.MediaItem
	seen := make(map[string]struct{})
	if ext, ok := data["media_extended"].([]any); ok {
		for _, raw := range ext {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			u := strings.TrimSpace(strVal(m["url"]))
			if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				continue
			}
			if _, dup := seen[u]; dup {
				continue
			}
			seen[u] = struct{}{}
			kind := model.MediaImage
			switch strings.ToLower(strings.TrimSpace(strVal(m["type"]))) {
			case "gif":
				kind = model.MediaDynamic
			case "video":
				kind = model.MediaVideo
			}
			var dur float64
			if d, ok := m["duration_millis"].(float64); ok && d > 0 {
				dur = d / 1000.0
			}
			out = append(out, model.MediaItem{
				Kind:            kind,
				URL:             u,
				ThumbnailURL:    strings.TrimSpace(strVal(m["thumbnail_url"])),
				DurationSeconds: dur,
			})
		}
	}
	if len(out) == 0 {
		if urls, ok := data["mediaURLs"].([]any); ok {
			for _, raw := range urls {
				u := strings.TrimSpace(strVal(raw))
				if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
					continue
				}
				if _, dup := seen[u]; dup {
					continue
				}
				seen[u] = struct{}{}
				kind := model.MediaImage
				if strings.Contains(strings.ToLower(u), ".mp4") {
					kind = model.MediaVideo
				}
				out = append(out, model.MediaItem{Kind: kind, URL: u})
			}
		}
	}
	return out
}

func parseQuote(data map[string]any) *model.Quote {
	q, ok := data["qrt"].(map[string]any)
	if !ok {
		return nil
	}
	handle := model.NormalizeUsername(strVal(q["user_screen_name"]))
	name := strings.TrimSpace(strVal(q["user_name"]))
	text := strings.TrimSpace(strVal(q["text"]))
	qURL := strings.TrimSpace(strVal(q["tweetURL"]))
	if qURL == "" {
		if qid := strings.TrimSpace(strVal(q["tweetID"])); qid != "" {
			qURL = model.CanonicalStatusURL(handle, qid)
		}
	}
	if handle == "" && text == "" && qURL == "" {
		return nil
	}
	sensitive, _ := q["possibly_sensitive"].(bool)
	return &model.Quote{
		AuthorName:     name,
		AuthorUsername: handle,
		Text:           text,
		URL:            qURL,
		Sensitive:      sensitive,
		Media:          parseMedia(q),
	}
}

func parseTime(data map[string]any) (time.Time, string) {
	if epoch, ok := data["date_epoch"].(float64); ok && epoch > 0 {
		utc := time.Unix(int64(epoch), 0).UTC()
		return utc, utc.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04")
	}
	if raw := strings.TrimSpace(strVal(data["date"])); raw != "" {
		for _, layout := range []string{time.RubyDate, time.RFC1123Z, time.RFC1123, time.RFC3339} {
			if t, err := time.Parse(layout, raw); err == nil {
				utc := t.UTC()
				return utc, utc.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04")
			}
		}
	}
	return time.Time{}, ""
}

func strVal(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return ""
	}
}
