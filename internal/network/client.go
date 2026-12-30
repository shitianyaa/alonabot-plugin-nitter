// Package network 提供 HTTP 客户端、代理分流、URL 安全校验与敏感地址脱敏。
package network

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ProxyScope 控制插件出站代理的生效范围。
type ProxyScope string

const (
	ProxyOff    ProxyScope = "off"
	ProxyAll    ProxyScope = "all"
	ProxyAPI    ProxyScope = "api"
	ProxyNitter ProxyScope = "nitter"
)

// 生产和真实联调使用相同的单次请求预算。
const (
	DefaultRequestTimeout = 12 * time.Second
	DefaultMediaTimeout   = 25 * time.Second
)

// DefaultUserAgent 是公共 API 与媒体下载的默认 UA。
const DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// Clients 持有不同出站策略的 HTTP 客户端，退出时统一关闭空闲连接。
type Clients struct {
	Direct *http.Client
	API    *http.Client
	Nitter *http.Client
	Media  *http.Client
}

// NewClients 按超时和代理范围构建共享客户端，代理配置非法时直接返回错误。
func NewClients(reqTimeout, mediaTimeout time.Duration, proxyEnabled bool, scope ProxyScope, proxyRaw string) (*Clients, error) {
	if reqTimeout <= 0 {
		reqTimeout = DefaultRequestTimeout
	}
	if mediaTimeout <= 0 {
		mediaTimeout = DefaultMediaTimeout
	}
	var proxyURL *url.URL
	effectiveScope := ProxyOff
	if proxyEnabled {
		effectiveScope = normalizeScope(scope)
		if effectiveScope != ProxyOff {
			u, err := ParseProxyURL(proxyRaw)
			if err != nil {
				return nil, err
			}
			proxyURL = u
		}
	}

	directReq := newHTTPClient(reqTimeout, nil)
	directMedia := newHTTPClient(mediaTimeout, nil)
	proxiedReq := directReq
	proxiedMedia := directMedia
	if proxyURL != nil {
		proxiedReq = newHTTPClient(reqTimeout, proxyURL)
		proxiedMedia = newHTTPClient(mediaTimeout, proxyURL)
	}

	c := &Clients{
		Direct: directReq,
		API:    directReq,
		Nitter: directReq,
		Media:  directMedia,
	}
	switch effectiveScope {
	case ProxyAll:
		c.API = proxiedReq
		c.Nitter = proxiedReq
		c.Media = proxiedMedia
	case ProxyAPI:
		c.API = proxiedReq
		c.Media = proxiedMedia
	case ProxyNitter:
		c.Nitter = proxiedReq
	}
	return c, nil
}

// CloseIdleConnections 释放所有底层传输层的空闲连接。
func (c *Clients) CloseIdleConnections() {
	if c == nil {
		return
	}
	seen := make(map[*http.Client]struct{}, 4)
	for _, client := range []*http.Client{c.Direct, c.API, c.Nitter, c.Media} {
		if client == nil {
			continue
		}
		if _, ok := seen[client]; ok {
			continue
		}
		seen[client] = struct{}{}
		client.CloseIdleConnections()
	}
}

func normalizeScope(s ProxyScope) ProxyScope {
	switch ProxyScope(strings.ToLower(strings.TrimSpace(string(s)))) {
	case ProxyAll:
		return ProxyAll
	case ProxyAPI:
		return ProxyAPI
	case ProxyNitter:
		return ProxyNitter
	default:
		return ProxyOff
	}
}

// ParseProxyURL 校验并返回 HTTP/HTTPS/SOCKS5 代理地址。
func ParseProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("已启用出站代理，请填写有效的代理地址")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return nil, errors.New("代理地址格式无效")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q", u.Scheme)
	}
}

// ValidateHTTPURL 校验请求 URL；allowPrivate=false 时阻止回环与内网 IP 字面量。
func ValidateHTTPURL(raw string, allowPrivate bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, errors.New("URL 格式无效")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("仅支持 http/https 协议，收到 %q", u.Scheme)
	}
	if !allowPrivate {
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
			return nil, errors.New("拒绝访问内网主机")
		}
		if ip := net.ParseIP(host); ip != nil && isPrivateIP(ip) {
			return nil, errors.New("拒绝访问内网 IP")
		}
	}
	return u, nil
}

func isPrivateIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

// ReadBodyLimited 读取不超过 maxBytes 的响应体，超限时返回错误。
func ReadBodyLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 5 << 20
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("响应体超过限制 (%d bytes)", maxBytes)
	}
	return data, nil
}

func newHTTPClient(timeout time.Duration, proxyURL *url.URL) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if proxyURL != nil {
		transport.Proxy = http.ProxyURL(proxyURL)
	} else {
		// 显式关闭代理时不继承环境变量，保持与配置策略一致。
		transport.Proxy = nil
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("重定向次数过多")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("拒绝非 HTTP 重定向")
			}
			return nil
		},
	}
}
