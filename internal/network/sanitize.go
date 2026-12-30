package network

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var urlUserInfoRE = regexp.MustCompile(`(https?|socks5h?)://[^/\s@]+@`)

// Sanitizer 对自建实例地址、路径密钥与代理地址执行统一脱敏，防止私有拓扑泄露到日志或回复中。
type Sanitizer struct {
	labels       map[string]string
	replacements []string
}

// NewSanitizer 从实例列表与代理地址构建只读脱敏器。
func NewSanitizer(instances []string, proxyURL string) *Sanitizer {
	s := &Sanitizer{
		labels: make(map[string]string, len(instances)),
	}
	var pairs []string
	for i, raw := range instances {
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		if trimmed == "" {
			continue
		}
		label := fmt.Sprintf("instance#%d", i+1)
		s.labels[trimmed] = label
		pairs = append(pairs, trimmed, "<"+label+">")
		if u, err := url.Parse(trimmed); err == nil && u.Host != "" {
			origin := u.Scheme + "://" + u.Host
			s.labels[origin] = label
			if origin != trimmed {
				pairs = append(pairs, origin, "<"+label+">")
			}
			if host := u.Host; host != "" {
				pairs = append(pairs, host, "<"+label+">")
			}
		}
	}
	if p := strings.TrimRight(strings.TrimSpace(proxyURL), "/"); p != "" {
		pairs = append(pairs, p, "<proxy>")
		if u, err := url.Parse(p); err == nil && u.Host != "" {
			pairs = append(pairs, u.Scheme+"://"+u.Host, "<proxy>")
			pairs = append(pairs, u.Host, "<proxy>")
		}
	}
	s.replacements = pairs
	return s
}

// InstanceLabel 返回实例对应的匿名标签（如 instance#1）。
func (s *Sanitizer) InstanceLabel(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s != nil {
		if label, ok := s.labels[trimmed]; ok {
			return label
		}
		if u, err := url.Parse(trimmed); err == nil && u.Host != "" {
			if label, ok := s.labels[u.Scheme+"://"+u.Host]; ok {
				return label
			}
		}
	}
	if trimmed == "" {
		return "unknown"
	}
	return "instance"
}

// Text 脱敏文本中的私有实例、代理和 URL 凭据。
func (s *Sanitizer) Text(input string) string {
	if input == "" {
		return ""
	}
	out := urlUserInfoRE.ReplaceAllString(input, "$1://<redacted>@")
	if s != nil && len(s.replacements) > 0 {
		out = strings.NewReplacer(s.replacements...).Replace(out)
	}
	return out
}

// Error 返回脱敏后的错误描述。
func (s *Sanitizer) Error(err error) string {
	if err == nil {
		return ""
	}
	return s.Text(err.Error())
}
