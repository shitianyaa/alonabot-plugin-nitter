// Package nitter 实现兼容 Nitter 与 Shitter 自建实例的 RSS、合并 RSS、HTML DOM 与 List 抓取。
package nitter

import (
	"encoding/base64"
	"encoding/xml"
	"html"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

var (
	pbsAuthorMediaRE = regexp.MustCompile(`^(?:media/|ext_tw_video_thumb/|amplify_video_thumb/|tweet_video_thumb/)`)
	proxyMediaRE     = regexp.MustCompile(`/(?:pic|video)/(?:media/|ext_tw_video_thumb/|amplify_video_thumb/|tweet_video_thumb/|video/)`)
	encodedPicRE     = regexp.MustCompile(`/pic/enc/([A-Za-z0-9_-]+)`)
	rtTitlePrefixRE  = regexp.MustCompile(`^RT\s+by\s+@?([A-Za-z0-9_]+)\s*:\s*`)
	nitterVideoRE    = regexp.MustCompile(`(?i)\.(?:mp4|m3u8)(?:\?|$)`)
)

type rssDocument struct {
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate"`
	GUID        string `xml:"guid"`
	Link        string `xml:"link"`
	Creator     string `xml:"creator"`
}

// ParseRSS 解析 Nitter / Shitter 的 RSS 2.0 响应，准确区分作者媒体与引用/卡片媒体。
func ParseRSS(r io.Reader, instanceBase, fallbackUser string) ([]model.Tweet, error) {
	var doc rssDocument
	if err := xml.NewDecoder(r).Decode(&doc); err != nil {
		return nil, err
	}
	out := make([]model.Tweet, 0, len(doc.Channel.Items))
	for _, item := range doc.Channel.Items {
		tw, ok := convertRSSItem(item, instanceBase, fallbackUser)
		if !ok {
			continue
		}
		out = append(out, tw)
	}
	return out, nil
}

func convertRSSItem(item rssItem, instanceBase, fallbackUser string) (model.Tweet, bool) {
	linkRaw := strings.TrimSpace(item.Link)
	if linkRaw == "" {
		linkRaw = strings.TrimSpace(item.GUID)
	}
	status, ok := model.ParseNitterStatusLink(linkRaw)
	if !ok {
		return model.Tweet{}, false
	}

	title := strings.TrimSpace(html.UnescapeString(item.Title))
	isRepost := false
	repostedBy := ""
	if m := rtTitlePrefixRE.FindStringSubmatch(title); len(m) == 2 {
		isRepost = true
		repostedBy = model.NormalizeUsername(m[1])
	}

	authorHandle := model.NormalizeUsername(item.Creator)
	if authorHandle == "" {
		authorHandle = status.Username
	}
	sourceUser := model.NormalizeUsername(fallbackUser)
	if sourceUser == "" {
		if repostedBy != "" {
			sourceUser = repostedBy
		} else {
			sourceUser = authorHandle
		}
	}

	text, mediaItems, hasAuthorMedia, quote := parseRSSDescriptionHTML(item.Description, instanceBase)
	if text == "" {
		text = strings.TrimSpace(rtTitlePrefixRE.ReplaceAllString(title, ""))
	}

	var publishedAt time.Time
	var publishedText string
	for _, layout := range []string{time.RFC1123Z, time.RFC1123, time.RFC822Z, time.RFC822} {
		if t, err := time.Parse(layout, strings.TrimSpace(item.PubDate)); err == nil {
			publishedAt = t.UTC()
			publishedText = publishedAt.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04")
			break
		}
	}

	return model.Tweet{
		ID:             status.StatusID,
		Username:       sourceUser,
		AuthorName:     authorHandle,
		AuthorHandle:   authorHandle,
		Text:           text,
		URL:            model.CanonicalStatusURL(authorHandle, status.StatusID),
		PublishedAt:    publishedAt,
		PublishedText:  publishedText,
		IsRepost:       isRepost,
		RepostedBy:     repostedBy,
		HasAuthorMedia: hasAuthorMedia || len(mediaItems) > 0,
		Media:          mediaItems,
		Quote:          quote,
	}, true
}

// parseRSSDescriptionHTML 用标准 HTML5 DOM 解析 RSS description，排除 blockquote/卡片/文章中的媒体。
func parseRSSDescriptionHTML(descHTML, instanceBase string) (text string, media []model.MediaItem, hasAuthorMedia bool, quote *model.Quote) {
	doc, err := xhtml.Parse(strings.NewReader(descHTML))
	if err != nil {
		return cleanWhitespace(descHTML), nil, false, nil
	}
	var textBuf strings.Builder
	var quoteBuf strings.Builder
	var quoteURL string
	seenMedia := make(map[string]struct{})

	var walk func(n *xhtml.Node, inQuote, inIgnored bool)
	walk = func(n *xhtml.Node, inQuote, inIgnored bool) {
		if n.Type == xhtml.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "blockquote" || hasClassPrefix(n, "quote") {
				inQuote = true
			}
			if hasAnyClass(n, "card", "card-container", "quote-card", "article") || isArticleAnchor(n) {
				inIgnored = true
			}
			switch tag {
			case "br":
				if inQuote {
					quoteBuf.WriteByte('\n')
				} else {
					textBuf.WriteByte('\n')
				}
			case "p":
				if inQuote && quoteBuf.Len() > 0 {
					quoteBuf.WriteByte('\n')
				} else if !inQuote && textBuf.Len() > 0 {
					textBuf.WriteByte('\n')
				}
			case "a":
				href := attrValue(n, "href")
				if inQuote && quoteURL == "" {
					if st, ok := model.ParseNitterStatusLink(href); ok {
						quoteURL = st.CanonicalURL
					}
				}
			case "video":
				if !inQuote && !inIgnored {
					hasAuthorMedia = true
					src := resolveMediaAttr(n, instanceBase)
					if src != "" {
						appendUniqueMedia(&media, seenMedia, model.MediaItem{
							Kind:         model.MediaVideo,
							URL:          src,
							ThumbnailURL: absURL(instanceBase, attrValue(n, "poster")),
							FromInstance: isSameInstance(src, instanceBase),
						})
					}
				}
			case "img":
				if !inQuote && !inIgnored {
					src := strings.TrimSpace(attrValue(n, "src"))
					if IsAuthorImageSrc(src) {
						hasAuthorMedia = true
						appendUniqueMedia(&media, seenMedia, imageItem(src, instanceBase))
					}
				}
			}
		} else if n.Type == xhtml.TextNode {
			if inQuote {
				quoteBuf.WriteString(n.Data)
			} else {
				textBuf.WriteString(n.Data)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, inQuote, inIgnored)
		}
	}
	walk(doc, false, false)

	text = restoreNitterLinks(cleanWhitespace(textBuf.String()), instanceBase)
	qText := restoreNitterLinks(cleanWhitespace(quoteBuf.String()), instanceBase)
	if qText != "" || quoteURL != "" {
		var qAuthor string
		if st, ok := model.ParseStatusLink(quoteURL); ok {
			qAuthor = st.Username
		}
		quote = &model.Quote{
			AuthorUsername: qAuthor,
			Text:           qText,
			URL:            quoteURL,
		}
	}
	return text, media, hasAuthorMedia, quote
}

// IsAuthorImageSrc 判断图片路径是否为作者媒体（完整兼容 Shitter/Nitter 的 /pic/enc/<base64url> 编码模式）。
func IsAuthorImageSrc(src string) bool {
	s := strings.TrimSpace(src)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Hostname(), "pbs.twimg.com") {
		return pbsAuthorMediaRE.MatchString(strings.TrimPrefix(u.Path, "/"))
	}
	if proxyMediaRE.MatchString(u.Path) {
		return true
	}
	decoded, ok := decodeBase64MediaPath(u.Path)
	if !ok {
		return false
	}
	trimmed := strings.TrimPrefix(decoded, "https://pbs.twimg.com/")
	trimmed = strings.TrimPrefix(trimmed, "http://pbs.twimg.com/")
	trimmed = strings.TrimPrefix(trimmed, "/")
	return pbsAuthorMediaRE.MatchString(trimmed)
}

func isVideoThumbSrc(src string) bool {
	lower := strings.ToLower(src)
	if strings.Contains(lower, "video_thumb") {
		return true
	}
	if decoded, ok := decodeBase64MediaPath(src); ok {
		return strings.Contains(strings.ToLower(decoded), "video_thumb")
	}
	return false
}

// decodeBase64MediaPath 解码 Shitter/Nitter base64Media 生成的 /pic/enc/<base64url> 路径。
func decodeBase64MediaPath(rawPath string) (string, bool) {
	m := encodedPicRE.FindStringSubmatch(rawPath)
	if len(m) != 2 {
		return "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(m[1])
	if err != nil {
		b, err = base64.URLEncoding.DecodeString(m[1])
		if err != nil {
			return "", false
		}
	}
	return string(b), true
}

func imageItem(src, instanceBase string) model.MediaItem {
	resolved, fromInstance := normalizeNitterMediaURL(src, instanceBase)
	item := model.MediaItem{Kind: model.MediaImage, URL: resolved, FromInstance: fromInstance}
	if isVideoThumbSrc(src) {
		item.Kind = model.MediaVideo
	} else if strings.HasPrefix(resolved, "https://pbs.twimg.com/media/") {
		// 普通图片优先保留实例给出的完整地址，实例不可用时再尝试直连。
		full := absURL(instanceBase, src)
		if u, err := url.Parse(full); err == nil && strings.Contains(u.Path, "/pic/media/") && isSameInstance(full, instanceBase) {
			item.URL, item.FallbackURL, item.FromInstance = full, resolved, true
		}
	}
	item.ThumbnailURL = item.URL
	return item
}

// normalizeNitterMediaURL 尽量把 /pic/orig/... 或 /pic/enc/... 还原为直连 pbs.twimg.com 或保留实例代理路径。
func normalizeNitterMediaURL(raw, instanceBase string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if decoded, ok := decodeBase64MediaPath(s); ok {
		if strings.HasPrefix(decoded, "https://") || strings.HasPrefix(decoded, "http://") {
			return decoded, false
		}
		trimmed := strings.TrimPrefix(decoded, "/")
		if pbsAuthorMediaRE.MatchString(trimmed) {
			return "https://pbs.twimg.com/" + trimmed, false
		}
	}
	if u, err := url.Parse(s); err == nil {
		if idx := strings.Index(u.Path, "/pic/"); idx >= 0 {
			rest := u.Path[idx+len("/pic/"):]
			rest = strings.TrimPrefix(rest, "orig/")
			if unescaped, err := url.PathUnescape(rest); err == nil {
				unescaped = strings.TrimPrefix(unescaped, "/")
				if pbsAuthorMediaRE.MatchString(unescaped) {
					return "https://pbs.twimg.com/" + unescaped, false
				}
			}
		}
	}
	full := absURL(instanceBase, s)
	return full, isSameInstance(full, instanceBase)
}

func resolveMediaAttr(n *xhtml.Node, instanceBase string) string {
	for _, key := range []string{"data-url", "src"} {
		if v := strings.TrimSpace(attrValue(n, key)); v != "" {
			return absURL(instanceBase, v)
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == xhtml.ElementNode && strings.EqualFold(c.Data, "source") {
			if v := strings.TrimSpace(attrValue(c, "src")); v != "" {
				return absURL(instanceBase, v)
			}
		}
	}
	return ""
}

func absURL(instanceBase, maybeRel string) string {
	v := strings.TrimSpace(html.UnescapeString(maybeRel))
	if v == "" {
		return ""
	}
	if strings.HasPrefix(v, "//") {
		return "https:" + v
	}
	if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
		return v
	}
	base := strings.TrimRight(strings.TrimSpace(instanceBase), "/")
	if base == "" {
		return v
	}
	// 如果自建实例带路径前缀，绝对路径 /pic/... 应挂到 origin；相对路径挂到 base。
	if strings.HasPrefix(v, "/") {
		if u, err := url.Parse(base); err == nil && u.Host != "" {
			// 若实例配置了密钥路径前缀，Nitter/Shitter 在反代子路径下返回 /my-key/pic/... 或 /pic/...
			if u.Path != "" && u.Path != "/" && !strings.HasPrefix(v, u.Path+"/") {
				return base + v
			}
			return u.Scheme + "://" + u.Host + v
		}
	}
	return base + "/" + strings.TrimLeft(v, "/")
}

func isSameInstance(target, instanceBase string) bool {
	tu, err1 := url.Parse(target)
	bu, err2 := url.Parse(instanceBase)
	if err1 != nil || err2 != nil || tu.Host == "" || bu.Host == "" {
		return false
	}
	return strings.EqualFold(tu.Host, bu.Host)
}

func restoreNitterLinks(text, instanceBase string) string {
	if text == "" || instanceBase == "" {
		return text
	}
	base := strings.TrimRight(strings.TrimSpace(instanceBase), "/")
	out := strings.ReplaceAll(text, base+"/", "https://x.com/")
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		origin := u.Scheme + "://" + u.Host
		out = strings.ReplaceAll(out, origin+"/", "https://x.com/")
	}
	return out
}

func appendUniqueMedia(dst *[]model.MediaItem, seen map[string]struct{}, item model.MediaItem) {
	if item.URL == "" {
		return
	}
	if _, dup := seen[item.URL]; dup {
		return
	}
	seen[item.URL] = struct{}{}
	*dst = append(*dst, item)
}

func cleanWhitespace(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
				blank = true
			}
			continue
		}
		out = append(out, t)
		blank = false
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func attrValue(n *xhtml.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func classSet(n *xhtml.Node) []string {
	return strings.Fields(strings.ToLower(attrValue(n, "class")))
}

func hasAnyClass(n *xhtml.Node, names ...string) bool {
	classes := classSet(n)
	for _, c := range classes {
		for _, want := range names {
			if c == want {
				return true
			}
		}
	}
	return false
}

func hasClassPrefix(n *xhtml.Node, prefix string) bool {
	for _, c := range classSet(n) {
		if c == prefix || strings.HasPrefix(c, prefix+"-") {
			return true
		}
	}
	return false
}

func isArticleAnchor(n *xhtml.Node) bool {
	if !strings.EqualFold(n.Data, "a") {
		return false
	}
	href := strings.ToLower(attrValue(n, "href"))
	return strings.Contains(href, "/i/article")
}
