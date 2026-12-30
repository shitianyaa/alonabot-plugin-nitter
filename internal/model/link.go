package model

import (
	"net/url"
	"regexp"
	"strings"
)

// StatusLink 表示聊天文本中提取出的合法 X/Twitter 状态链接。
type StatusLink struct {
	Username     string
	StatusID     string
	CanonicalURL string
	RawURL       string
}

var (
	statusURLCandidateRE = regexp.MustCompile(`(?i)https?://[^\s<>"'()\[\]{}。，、！？；：（）【】《》「」『』]+`)
	allowedStatusHosts   = map[string]struct{}{
		"x.com":              {},
		"www.x.com":          {},
		"mobile.x.com":       {},
		"twitter.com":        {},
		"www.twitter.com":    {},
		"mobile.twitter.com": {},
		"m.twitter.com":      {},
		"fxtwitter.com":      {},
		"www.fxtwitter.com":  {},
		"vxtwitter.com":      {},
		"www.vxtwitter.com":  {},
		"fixupx.com":         {},
		"www.fixupx.com":     {},
		"fixvx.com":          {},
		"www.fixvx.com":      {},
	}
)

// ParseStatusLink 严格校验域名与 /<user>/status/<digits>（或 /i/status/<digits>）路径。
func ParseStatusLink(raw string) (StatusLink, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), ".,;:!?。，、！？；：）)】》」』\"'")
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return StatusLink{}, false
	}
	host := strings.ToLower(u.Hostname())
	if _, ok := allowedStatusHosts[host]; !ok {
		return StatusLink{}, false
	}
	return parseStatusPath(u.Path, trimmed)
}

// ParseNitterStatusLink 从任意自建 Nitter/Shitter 路径中提取状态链接（不校验域名白名单）。
func ParseNitterStatusLink(raw string) (StatusLink, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return StatusLink{}, false
	}
	return parseStatusPath(u.Path, raw)
}

func parseStatusPath(path, raw string) (StatusLink, bool) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for i := 0; i+1 < len(segs); i++ {
		if !strings.EqualFold(segs[i], "status") && !strings.EqualFold(segs[i], "statuses") {
			continue
		}
		id := segs[i+1]
		if !IsNumericID(id) {
			continue
		}
		user := ""
		if i > 0 {
			cand := segs[i-1]
			if strings.EqualFold(cand, "web") && i >= 2 && strings.EqualFold(segs[i-2], "i") {
				user = ""
			} else if !strings.EqualFold(cand, "i") {
				user = NormalizeUsername(cand)
			}
		}
		return StatusLink{
			Username:     user,
			StatusID:     id,
			CanonicalURL: CanonicalStatusURL(user, id),
			RawURL:       raw,
		}, true
	}
	return StatusLink{}, false
}

// ExtractStatusLinks 从聊天正文中提取去重后的推文链接（按出现顺序，同一状态 ID 只保留首个）。
func ExtractStatusLinks(text string) []StatusLink {
	matches := statusURLCandidateRE.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]StatusLink, 0, len(matches))
	for _, m := range matches {
		link, ok := ParseStatusLink(m)
		if !ok {
			continue
		}
		if _, dup := seen[link.StatusID]; dup {
			continue
		}
		seen[link.StatusID] = struct{}{}
		out = append(out, link)
	}
	return out
}
