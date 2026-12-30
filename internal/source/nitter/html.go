package nitter

import (
	"io"
	"net/url"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

// PageKind 对 Nitter / Shitter HTML 响应进行页面分类，避免把维护/登录页当成真实空页。
type PageKind string

const (
	PageTimeline  PageKind = "timeline"
	PageEmpty     PageKind = "empty"
	PageChallenge PageKind = "challenge"
)

// HTMLPage 保存单页 HTML 时间线或 List 解析结果。
type HTMLPage struct {
	Kind         PageKind
	Tweets       []model.Tweet
	NextCursor   string
	RawItemCount int
}

// ParseTimelineHTML 使用标准 HTML5 DOM 解析 Nitter / Shitter 的用户时间线与 List 页面。
func ParseTimelineHTML(r io.Reader, instanceBase, fallbackUser string) (HTMLPage, error) {
	rawBytes, err := io.ReadAll(r)
	if err != nil {
		return HTMLPage{}, err
	}
	htmlText := string(rawBytes)
	doc, err := xhtml.Parse(strings.NewReader(htmlText))
	if err != nil {
		return HTMLPage{}, err
	}

	page := HTMLPage{}
	var (
		hasTimelineContainer bool
		hasEmptyBanner       bool
		hasErrorPanel        bool
	)

	var visit func(n *xhtml.Node)
	visit = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			if hasAnyClass(n, "timeline", "timeline-container") {
				hasTimelineContainer = true
			}
			if hasAnyClass(n, "error-panel") {
				hasErrorPanel = true
			}
			if hasAnyClass(n, "timeline-none") {
				hasEmptyBanner = true
			}
			if hasAnyClass(n, "show-more") && page.NextCursor == "" {
				if cur := extractCursorFromShowMore(n); cur != "" {
					page.NextCursor = cur
				}
			}
			if hasAnyClass(n, "timeline-item") && !hasAnyClass(n, "show-more", "unavailable") {
				page.RawItemCount++
				if tw, ok := parseTimelineItemNode(n, instanceBase, fallbackUser); ok {
					page.Tweets = append(page.Tweets, tw)
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			visit(c)
		}
	}
	visit(doc)

	switch {
	case len(page.Tweets) > 0:
		page.Kind = PageTimeline
	case hasErrorPanel || looksLikeChallengePage(htmlText):
		page.Kind = PageChallenge
	case hasTimelineContainer || hasEmptyBanner:
		page.Kind = PageEmpty
	default:
		page.Kind = PageChallenge
	}
	return page, nil
}

func looksLikeChallengePage(text string) bool {
	lower := strings.ToLower(text)
	for _, needle := range []string{
		"making sure you're not a bot",
		"verify you are human",
		"cf-browser-verification",
		"rate limit exceeded",
		"instance has been rate limited",
		"tweets are protected",
		"account suspended",
		"user not found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func parseTimelineItemNode(item *xhtml.Node, instanceBase, fallbackUser string) (model.Tweet, bool) {
	// 跳过置顶推文，避免陈旧置顶污染首屏水位和最新判断。
	if containsClass(item, "pinned") {
		return model.Tweet{}, false
	}

	var (
		statusLink  model.StatusLink
		hasStatus   bool
		authorName  string
		authorUser  string
		repostedBy  string
		isRepost    bool
		tweetText   string
		pubTitle    string
		quote       *model.Quote
		mediaItems  []model.MediaItem
		seenMedia   = make(map[string]struct{})
		hasAuthorMd bool
	)

	var walk func(n *xhtml.Node, inQuote bool)
	walk = func(n *xhtml.Node, inQuote bool) {
		if n.Type == xhtml.ElementNode {
			if hasAnyClass(n, "quote") {
				if quote == nil {
					quote = parseQuoteNode(n, instanceBase)
				}
				return
			}
			if hasAnyClass(n, "tweet-link") && !hasStatus {
				if st, ok := model.ParseNitterStatusLink(attrValue(n, "href")); ok {
					statusLink = st
					hasStatus = true
				}
			}
			if hasAnyClass(n, "retweet-header") {
				isRepost = true
				repostedBy = extractRetweetUser(innerText(n))
			}
			if hasAnyClass(n, "fullname") && authorName == "" && !inQuote {
				authorName = strings.TrimSpace(innerText(n))
			}
			if hasAnyClass(n, "username") && authorUser == "" && !inQuote {
				authorUser = model.NormalizeUsername(innerText(n))
			}
			if hasAnyClass(n, "tweet-date") && pubTitle == "" && !inQuote {
				if a := findFirstTag(n, "a"); a != nil {
					pubTitle = strings.TrimSpace(attrValue(a, "title"))
					if !hasStatus {
						if st, ok := model.ParseNitterStatusLink(attrValue(a, "href")); ok {
							statusLink = st
							hasStatus = true
						}
					}
				}
			}
			if hasAnyClass(n, "tweet-content") && tweetText == "" && !inQuote {
				tweetText = restoreNitterLinks(cleanWhitespace(innerTextWithBreaks(n)), instanceBase)
			}
			if hasAnyClass(n, "attachments") && !inQuote {
				collectAttachmentsNode(n, instanceBase, &mediaItems, seenMedia, &hasAuthorMd)
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, inQuote)
		}
	}
	walk(item, false)

	if !hasStatus {
		return model.Tweet{}, false
	}
	if authorUser == "" {
		authorUser = statusLink.Username
	}
	if authorName == "" {
		authorName = authorUser
	}
	sourceUser := model.NormalizeUsername(fallbackUser)
	if sourceUser == "" {
		sourceUser = authorUser
	}

	publishedAt, publishedText := parseNitterDate(pubTitle)
	return model.Tweet{
		ID:             statusLink.StatusID,
		Username:       sourceUser,
		AuthorName:     authorName,
		AuthorHandle:   authorUser,
		Text:           tweetText,
		URL:            model.CanonicalStatusURL(authorUser, statusLink.StatusID),
		PublishedAt:    publishedAt,
		PublishedText:  publishedText,
		IsRepost:       isRepost,
		RepostedBy:     repostedBy,
		HasAuthorMedia: hasAuthorMd || len(mediaItems) > 0,
		Media:          mediaItems,
		Quote:          quote,
	}, true
}

func collectAttachmentsNode(root *xhtml.Node, instanceBase string, dst *[]model.MediaItem, seen map[string]struct{}, hasAuthor *bool) {
	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			if hasAnyClass(n, "card", "card-container") || isArticleAnchor(n) {
				return
			}
			tag := strings.ToLower(n.Data)
			switch tag {
			case "video":
				*hasAuthor = true
				kind := model.MediaVideo
				if hasAnyClass(n, "gif") {
					kind = model.MediaDynamic
				}
				src := resolveMediaAttr(n, instanceBase)
				poster := absURL(instanceBase, attrValue(n, "poster"))
				if src == "" {
					src = poster
				}
				if src != "" {
					appendUniqueMedia(dst, seen, model.MediaItem{
						Kind:         kind,
						URL:          src,
						ThumbnailURL: poster,
						FromInstance: isSameInstance(src, instanceBase),
					})
				}
				return
			case "a":
				if hasAnyClass(n, "still-image") {
					href := strings.TrimSpace(attrValue(n, "href"))
					if href != "" && IsAuthorImageSrc(href) {
						*hasAuthor = true
						u, fromInst := normalizeNitterMediaURL(href, instanceBase)
						appendUniqueMedia(dst, seen, model.MediaItem{
							Kind:         model.MediaImage,
							URL:          u,
							FromInstance: fromInst,
						})
						return
					}
				}
			case "img":
				src := strings.TrimSpace(attrValue(n, "src"))
				if IsAuthorImageSrc(src) {
					*hasAuthor = true
					u, fromInst := normalizeNitterMediaURL(src, instanceBase)
					kind := model.MediaImage
					if isVideoThumbSrc(src) {
						kind = model.MediaVideo
					}
					appendUniqueMedia(dst, seen, model.MediaItem{
						Kind:         kind,
						URL:          u,
						ThumbnailURL: u,
						FromInstance: fromInst,
					})
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
}

func parseQuoteNode(root *xhtml.Node, instanceBase string) *model.Quote {
	var qAuthor, qName, qText, qURL string
	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			if hasAnyClass(n, "quote-link") && qURL == "" {
				if st, ok := model.ParseNitterStatusLink(attrValue(n, "href")); ok {
					qURL = st.CanonicalURL
					if qAuthor == "" {
						qAuthor = st.Username
					}
				}
			}
			if hasAnyClass(n, "fullname") && qName == "" {
				qName = strings.TrimSpace(innerText(n))
			}
			if hasAnyClass(n, "username") && qAuthor == "" {
				qAuthor = model.NormalizeUsername(innerText(n))
			}
			if hasAnyClass(n, "quote-text") && qText == "" {
				qText = restoreNitterLinks(cleanWhitespace(innerTextWithBreaks(n)), instanceBase)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	if qAuthor == "" && qText == "" && qURL == "" {
		return nil
	}
	return &model.Quote{
		AuthorName:     qName,
		AuthorUsername: qAuthor,
		Text:           qText,
		URL:            qURL,
	}
}

func extractCursorFromShowMore(n *xhtml.Node) string {
	a := findFirstTag(n, "a")
	if a == nil {
		return ""
	}
	href := strings.TrimSpace(attrValue(a, "href"))
	if href == "" {
		return ""
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("cursor"))
}

func extractRetweetUser(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	return model.NormalizeUsername(fields[0])
}

func parseNitterDate(raw string) (time.Time, string) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "·", ""))
	if s == "" {
		return time.Time{}, ""
	}
	for _, layout := range []string{
		"Jan 2, 2006 3:04 PM UTC",
		"Jan 2, 2006  3:04 PM UTC",
		time.RFC1123,
		time.RFC1123Z,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			utc := t.UTC()
			return utc, utc.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04")
		}
	}
	return time.Time{}, raw
}

func containsClass(root *xhtml.Node, class string) bool {
	found := false
	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		if found {
			return
		}
		if n.Type == xhtml.ElementNode && hasAnyClass(n, class) {
			found = true
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return found
}

func findFirstTag(root *xhtml.Node, tag string) *xhtml.Node {
	var walk func(n *xhtml.Node) *xhtml.Node
	walk = func(n *xhtml.Node) *xhtml.Node {
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, tag) {
			return n
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if hit := walk(c); hit != nil {
				return hit
			}
		}
		return nil
	}
	return walk(root)
}

func innerText(root *xhtml.Node) string {
	var b strings.Builder
	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return b.String()
}

func innerTextWithBreaks(root *xhtml.Node) string {
	var b strings.Builder
	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		switch n.Type {
		case xhtml.TextNode:
			b.WriteString(n.Data)
		case xhtml.ElementNode:
			if strings.EqualFold(n.Data, "br") {
				b.WriteByte('\n')
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return b.String()
}
